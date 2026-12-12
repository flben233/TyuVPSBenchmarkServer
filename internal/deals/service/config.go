package service

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/andybalholm/cascadia"
)

//go:embed sources.json
var defaultSources []byte

type Settings struct {
	Sources   []Source   `json:"sources"`
	Merchants []Merchant `json:"merchants"`
}

type Source struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Kind            string            `json:"kind"`
	URL             string            `json:"url"`
	Merchant        string            `json:"merchant"`
	Forum           string            `json:"forum"`
	Categories      []string          `json:"categories"`
	Hosts           []string          `json:"hosts"`
	Interval        string            `json:"interval"`
	ContentSelector string            `json:"content_selector"`
	ItemSelector    string            `json:"item_selector"`
	IndexURL        string            `json:"index_url"`
	Workflow        string            `json:"workflow"`
	Browser         bool              `json:"browser"`
	Images          []string          `json:"image_hosts"`
	Senders         []string          `json:"senders"`
	Views           map[string]string `json:"views"`
	MaxFetch        int               `json:"max_fetch"`
}

type Merchant struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Hosts         []string            `json:"hosts"`
	Aliases       []string            `json:"aliases"`
	ForumAccounts map[string][]string `json:"forum_accounts"`
	Affiliate     *AffiliateRule      `json:"affiliate"`
}

type AffiliateRule struct {
	Parameter       string `json:"parameter"`
	Value           string `json:"value"`
	ProductParam    string `json:"product_param"`
	ProductPath     string `json:"product_path"`
	TargetPath      string `json:"target_path"`
	WrapperURL      string `json:"wrapper_url"`
	TargetParameter string `json:"target_parameter"`
	ExampleProduct  string `json:"example_product"`
	ExampleResult   string `json:"example_result"`
}

// LoadSettings loads a replacement source registry, or the bundled starter registry.
func LoadSettings(path string) (Settings, error) {
	data := defaultSources
	if path != "" {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return Settings{}, err
		}
	}
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, err
	}
	return settings, settings.validate()
}

func (settings Settings) validate() error {
	merchants := make(map[string]Merchant, len(settings.Merchants))
	owners := make(map[string]string)
	for _, merchant := range settings.Merchants {
		if merchant.ID == "" || merchant.Name == "" || len(merchant.Hosts) == 0 {
			return fmt.Errorf("merchant requires id, name and hosts")
		}
		if _, exists := merchants[merchant.ID]; exists {
			return fmt.Errorf("duplicate merchant %q", merchant.ID)
		}
		merchants[merchant.ID] = merchant
		for _, host := range merchant.Hosts {
			if !validHost(host) || (owners[host] != "" && owners[host] != merchant.ID) {
				return fmt.Errorf("invalid or shared merchant host %q", host)
			}
			owners[host] = merchant.ID
		}
		if merchant.Affiliate != nil {
			rule := merchant.Affiliate
			got, replaced := merchant.PurchaseLink(rule.ExampleProduct)
			want, valid := publicURL(rule.ExampleResult)
			if !replaced || !valid || canonicalURL(got) != canonicalURL(want.String()) {
				return fmt.Errorf("affiliate rule for %q must reproduce its confirmed example", merchant.ID)
			}
		}
	}
	ids := make(map[string]bool, len(settings.Sources))
	for _, source := range settings.Sources {
		parsed, valid := publicURL(source.URL)
		if source.ID == "" || source.Name == "" || ids[source.ID] || (!valid && source.Kind != "email") || source.MaxFetch < 0 || source.MaxFetch > 4 {
			return fmt.Errorf("invalid or duplicate source %q", source.ID)
		}
		ids[source.ID] = true
		if source.IndexURL != "" {
			index, ok := publicURL(source.IndexURL)
			if !ok || source.Kind != "rss" || source.ItemSelector == "" || !slices.Contains(source.allowedHosts(), index.Hostname()) {
				return fmt.Errorf("invalid announcement index for %s", source.ID)
			}
		}
		if source.Interval != "" {
			interval, err := time.ParseDuration(source.Interval)
			if err != nil || interval < time.Minute {
				return fmt.Errorf("source %q interval must be at least one minute", source.ID)
			}
		}
		for _, host := range source.Images {
			if !validHost(host) {
				return fmt.Errorf("invalid image host for %s", source.ID)
			}
		}
		if len(source.Workflow) > 2000 || len(source.Views) > 15 {
			return fmt.Errorf("workflow too large for %s", source.ID)
		}
		if source.Kind == "email" {
			if _, ok := merchants[source.Merchant]; !ok || len(source.Senders) == 0 {
				return fmt.Errorf("email source %s needs merchant and senders", source.ID)
			}
			for _, sender := range source.Senders {
				name, domain, ok := strings.Cut(sender, "@")
				if !ok || name == "" || sender != strings.ToLower(sender) || strings.ContainsAny(name, "* \t\r\n") || !validHost(domain) {
					return fmt.Errorf("email source %s requires exact lowercase sender addresses", source.ID)
				}
			}
			continue
		}
		switch source.Kind {
		case "rss", "page", "forum", "telegram":
		default:
			return fmt.Errorf("invalid kind for source %q", source.ID)
		}
		if source.Kind == "telegram" && (parsed.Hostname() != "t.me" ||
			!strings.HasPrefix(parsed.Path, "/s/") || source.Merchant == "") {
			return fmt.Errorf("source %q needs a registered public Telegram channel", source.ID)
		}
		if source.Merchant != "" {
			merchant, found := merchants[source.Merchant]
			if !found || (source.Kind != "telegram" && !slices.Contains(merchant.Hosts, parsed.Hostname())) {
				return fmt.Errorf("source %q does not belong to its merchant", source.ID)
			}
			for _, host := range source.Hosts {
				if source.Kind != "telegram" && !slices.Contains(merchant.Hosts, host) {
					return fmt.Errorf("source %q redirects outside its merchant", source.ID)
				}
			}
		}
		for _, host := range source.Hosts {
			if !validHost(host) {
				return fmt.Errorf("invalid host %q for source %q", host, source.ID)
			}
		}
		for _, selector := range []string{source.ContentSelector, source.ItemSelector} {
			if selector != "" {
				if _, err := cascadia.Compile(selector); err != nil {
					return fmt.Errorf("invalid selector for source %q: %w", source.ID, err)
				}
			}
		}
	}
	return nil
}

func (source Source) pollInterval(update time.Duration) time.Duration {
	if source.Interval != "" {
		interval, _ := time.ParseDuration(source.Interval)
		return interval
	}
	if source.Kind == "page" || (source.Kind == "rss" && source.Merchant != "") {
		return update
	}
	return 5 * time.Minute
}

func (source Source) allowedHosts() []string {
	parsed, _ := publicURL(source.URL)
	if parsed == nil {
		return source.Hosts
	}
	return append([]string{parsed.Hostname()}, source.Hosts...)
}

func validHost(host string) bool {
	return host == strings.ToLower(host) && strings.Contains(host, ".") &&
		!strings.HasSuffix(host, ".") && !strings.HasSuffix(host, ".localhost") &&
		net.ParseIP(host) == nil && !strings.ContainsAny(host, "/:@?#%\\ \t\n")
}

func publicURL(raw string) (*url.URL, bool) {
	if len(raw) > 4096 {
		return nil, false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil ||
		(parsed.Port() != "" && parsed.Port() != "443") ||
		!validHost(strings.ToLower(parsed.Hostname())) {
		return nil, false
	}
	parsed.Host = strings.ToLower(parsed.Hostname())
	return parsed, true
}

func canonicalURL(raw string) string {
	parsed, valid := publicURL(raw)
	if !valid {
		return ""
	}
	parsed.RawQuery = parsed.Query().Encode()
	parsed.Fragment = ""
	return parsed.String()
}

// PurchaseLink substitutes an operator-approved affiliate format only for a
// matching product URL. The source URL and unrelated checkout fields stay intact.
func (merchant Merchant) PurchaseLink(original string) (string, bool) {
	rule := merchant.Affiliate
	target, valid := publicURL(original)
	if !valid || rule == nil || !slices.Contains(merchant.Hosts, target.Hostname()) ||
		rule.Parameter == "" || rule.Value == "" || (rule.ProductParam == "" && rule.ProductPath == "") ||
		rule.ProductPath == "/" || strings.EqualFold(rule.ProductParam, rule.Parameter) ||
		slices.Contains([]string{"a", "pid", "gid", "sku", "billingcycle", "promocode", "coupon", "location", "region", "currency"},
			strings.ToLower(rule.Parameter)) {
		return original, false
	}
	values, err := url.ParseQuery(target.RawQuery)
	if err != nil || (rule.ProductParam != "" && values.Get(rule.ProductParam) == "") ||
		(rule.ProductPath != "" && target.Path != rule.ProductPath &&
			!strings.HasPrefix(target.Path, strings.TrimRight(rule.ProductPath, "/")+"/")) {
		return original, false
	}
	if rule.WrapperURL != "" {
		wrapper, valid := publicURL(rule.WrapperURL)
		if !valid || rule.TargetPath != "" || rule.TargetParameter == "" || rule.TargetParameter == rule.Parameter {
			return original, false
		}
		values.Del(rule.Parameter)
		target.RawQuery = values.Encode()
		query := wrapper.Query()
		query.Set(rule.Parameter, rule.Value)
		query.Set(rule.TargetParameter, target.String())
		wrapper.RawQuery = query.Encode()
		return wrapper.String(), true
	}
	if rule.TargetPath != "" {
		if !strings.HasPrefix(rule.TargetPath, "/") || strings.ContainsAny(rule.TargetPath, "?#\\") {
			return original, false
		}
		target.Path, target.RawPath = rule.TargetPath, ""
	}
	values.Set(rule.Parameter, rule.Value)
	target.RawQuery = values.Encode()
	return target.String(), true
}
