package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/andybalholm/cascadia"
)

// Settings 是 sources.json 的完整导入/导出格式，不包含邮箱凭据和模型密钥。
type Settings struct {
	Sources   []Source   `json:"sources"`   // 关联来源列表
	Merchants []Merchant `json:"merchants"` // 商家列表
}

// Source 一条发现入口及其提取和访问约束。
type Source struct {
	ID              string            `json:"id"`                      // 记录标识
	Name            string            `json:"name"`                    // 展示名称
	Kind            string            `json:"kind"`                    // 来源类别
	URL             string            `json:"url"`                     // 公开来源链接
	Merchant        string            `json:"merchant"`                // 引用的商家 ID
	Forum           string            `json:"forum"`                   // 跨订阅共用的论坛标识
	Categories      []string          `json:"categories"`              // 订阅分类
	Hosts           []string          `json:"hosts"`                   // 允许访问的域名
	Interval        string            `json:"interval"`                // 独立轮询时长
	ContentSelector string            `json:"content_selector"`        // 商品区域、首帖正文或单条 Telegram 内容
	ItemSelector    string            `json:"item_selector"`           // 区域内的套餐卡、列表链接或 Telegram 消息容器
	IndexURL        string            `json:"index_url"`               // 补充订阅缺失公告的索引页
	Workflow        string            `json:"workflow"`                // 运营者维护的来源 Skill 正文
	CampaignName    string            `json:"campaign_name,omitempty"` // 单活动官网页的固定名称，跨来源引用该页时共用
	Browser         bool              `json:"browser"`                 // 是否允许浏览器渲染
	Images          []string          `json:"image_hosts"`             // 允许加载图片的附加域名
	Senders         []string          `json:"senders"`                 // 邮件来源的精确发件地址
	Views           map[string]string `json:"views"`                   // 仅兼容已保存的来源清单，不向 MCP 提供点击选择器
	MaxFetch        int               `json:"max_fetch"`               // 跟进链接的数量上限
}

// Merchant 人工确认的商家身份、域名及推广规则。
type Merchant struct {
	ID            string              `json:"id"`             // 记录标识
	Name          string              `json:"name"`           // 展示名称
	Hosts         []string            `json:"hosts"`          // 允许访问的域名
	Aliases       []string            `json:"aliases"`        // 商家别名
	ForumAccounts map[string][]string `json:"forum_accounts"` // 按论坛归组的已确认商家账号
	Affiliate     *AffiliateRule      `json:"affiliate"`      // 经样例验证的推广规则
}

// AffiliateRule 仅对能复现已确认样例的商品链接应用的替换规则。
type AffiliateRule struct {
	Parameter       string `json:"parameter"`        // 推广参数名
	Value           string `json:"value"`            // 站主推广标识
	ProductParam    string `json:"product_param"`    // 标识具体商品的查询参数
	ProductPath     string `json:"product_path"`     // 允许转换的商品路径
	TargetPath      string `json:"target_path"`      // 转换后的目标路径
	WrapperURL      string `json:"wrapper_url"`      // 包装商品地址的推广入口
	TargetParameter string `json:"target_parameter"` // 包装链接中的目标参数名
	ExampleProduct  string `json:"example_product"`  // 已确认的原始商品地址
	ExampleResult   string `json:"example_result"`   // 应复现的推广地址
}

/*
LoadSettings
@Description 仅用于显式指定文件的离线预览，服务端启动只读取 SQLite。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param path string 离线清单路径
@Return settings Settings 商家和来源配置
@Return err error 失败原因，成功为 nil
@Modify description 仅供离线预览显式读取文件。
*/
func LoadSettings(path string) (Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Settings{}, err
	}
	return ParseSettings(data)
}

/*
ParseSettings
@Description 与预览共用严格校验，避免拼错字段或误上传空对象时清空生产配置。
@Create OpenCode 2026-12-12 20:11:26
@Param data []byte 上传或预览的清单字节
@Return settings Settings 商家和来源配置
@Return err error 失败原因，成功为 nil
*/
func ParseSettings(data []byte) (Settings, error) {
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return Settings{}, fmt.Errorf("只允许一个 JSON 对象")
	}
	if settings.Sources == nil || settings.Merchants == nil {
		return Settings{}, fmt.Errorf("必须包含 merchants 和 sources 数组")
	}
	return settings, settings.validate()
}

/*
validate
@Description 校验商家归属、推广样例和各来源的配置约束。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return err error 失败原因，成功为 nil
@Modify description 增加视图、选择器适用范围及管理标识检查。
@Modify description 扩展 Skill 长度，校验单活动官网页的名称及冲突。
*/
func (settings Settings) validate() error {
	merchants := make(map[string]Merchant, len(settings.Merchants))
	owners := make(map[string]string)
	for _, merchant := range settings.Merchants {
		if !validID(merchant.ID) || strings.TrimSpace(merchant.Name) == "" || len(merchant.Hosts) == 0 {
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
	campaigns := map[string]string{}
	for _, source := range settings.Sources {
		parsed, valid := publicURL(source.URL)
		if !validID(source.ID) || strings.TrimSpace(source.Name) == "" || ids[source.ID] || (!valid && source.Kind != "email") || source.MaxFetch < 0 || source.MaxFetch > 4 {
			return fmt.Errorf("invalid or duplicate source %q", source.ID)
		}
		ids[source.ID] = true
		if name := source.CampaignName; name != "" {
			key := canonicalURL(source.URL)
			if source.Kind != "page" || source.Merchant == "" || name != strings.TrimSpace(name) || len(name) > 160 || campaigns[key] != "" && campaigns[key] != name {
				return fmt.Errorf("invalid or conflicting campaign_name for %s", source.ID)
			}
			campaigns[key] = name
		}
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
		for _, host := range slices.Concat(source.Images, source.Hosts) {
			if !validHost(host) {
				return fmt.Errorf("invalid host %q for source %q", host, source.ID)
			}
		}
		if len(source.Workflow) > 16000 || len(source.Views) > 15 {
			return fmt.Errorf("workflow too large for %s", source.ID)
		}
		for name, selector := range source.Views {
			if name == "" || name == "cart" || name == "default" || len(name) > 160 || !source.Browser || len(selector) > 300 || strings.TrimSpace(selector) == "" {
				return fmt.Errorf("invalid browser view for %s", source.ID)
			}
		}
		if source.Kind == "rss" && source.IndexURL == "" && source.ItemSelector != "" {
			return fmt.Errorf("%s: RSS 按条目解析，item_selector 仅用于 index_url", source.ID)
		}
		if source.Kind == "email" {
			if source.URL != "" || source.ItemSelector != "" || source.ContentSelector != "" {
				return fmt.Errorf("%s: 邮件来源不使用 URL 或 CSS 选择器", source.ID)
			}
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
		for _, selector := range []string{source.ContentSelector, source.ItemSelector} {
			if selector != "" {
				if _, err := cascadia.Compile(selector); err != nil {
					return fmt.Errorf("invalid selector %q for source %q: %w", selector, source.ID, err)
				}
			}
		}
	}
	return nil
}

/*
pollInterval
@Description 选择单源轮询周期，未指定时按来源类型使用默认值。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param update time.Duration 上新周期
@Return interval time.Duration 实际轮询间隔
*/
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

/*
allowedHosts
@Description 合并入口域名与人工批准的附加访问域名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return hosts []string 允许访问的域名
*/
func (source Source) allowedHosts() []string {
	parsed, _ := publicURL(source.URL)
	if parsed == nil {
		return source.Hosts
	}
	return append([]string{parsed.Hostname()}, source.Hosts...)
}

/*
validID
@Description 限定标识长度并拒绝空白或分隔符，保证后台能按键操作。
@Create OpenCode 2026-12-12 20:11:26
@Param id string 待查询的标识
@Return valid bool 标识能否用于管理操作
*/
func validID(id string) bool {
	return id != "" && len(id) <= 160 && !strings.ContainsAny(id, " \t\r\n\x00")
}

/*
validHost
@Description 拒绝 IP、非小写域名和含 URL 分隔符的主机名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param host string 待校验的域名
@Return valid bool 是否符合主机名约束
*/
func validHost(host string) bool {
	return host == strings.ToLower(host) && strings.Contains(host, ".") &&
		!strings.HasSuffix(host, ".") && !strings.HasSuffix(host, ".localhost") &&
		net.ParseIP(host) == nil && !strings.ContainsAny(host, "/:@?#%\\ \t\n")
}

/*
publicURL
@Description 校验 HTTPS、端口及主机名，实际连接时另行检查解析出的 IP。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param raw string 原始地址
@Return target *url.URL 校验后的目标地址
@Return valid bool 是否通过静态 URL 校验
*/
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

/*
canonicalURL
@Description 统一查询参数次序并去掉片段，供证据地址比对。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param raw string 原始地址
@Return url string 规范化链接，无效时为空
*/
func canonicalURL(raw string) string {
	parsed, valid := publicURL(raw)
	if !valid {
		return ""
	}
	parsed.RawQuery = parsed.Query().Encode()
	parsed.Fragment = ""
	return parsed.String()
}

/*
PurchaseLink
@Description 仅对匹配的商品应用人工确认的推广规则，保留结算参数，失败返回原地址。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param original string 原始购买链接
@Return url string 实际展示的购买地址
@Return applied bool 是否使用了推广规则
*/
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
