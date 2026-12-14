package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"github.com/andybalholm/cascadia"
)

// Settings 是 sources.json 的完整导入/导出格式，不包含邮箱凭据和模型密钥。
type Settings struct {
	legacyIDs map[string][]string // 未确认商家只保留历史键映射，不进入官方域名索引
	Sources   []Source            `json:"sources"`             // 关联来源列表
	Merchants []Merchant          `json:"merchants,omitempty"` // 兼容历史清单；导出时不包含商家
}

// Source 一条发现入口及其提取和访问约束。
type Source struct {
	ID              string            `json:"id"`                      // 记录标识
	Name            string            `json:"name"`                    // 展示名称
	Kind            string            `json:"kind"`                    // 来源类别
	URL             string            `json:"url"`                     // 公开来源链接
	Merchant        string            `json:"merchant,omitempty"`      // 兼容旧清单；新清单加载后按域名解析
	OfficialHost    string            `json:"official_host,omitempty"` // 经管理员确认的渠道官网；独立于采集域名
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
	Cart            bool              `json:"cart,omitempty"`          // 复查时允许在部署授权的商家站点匿名试券
	Images          []string          `json:"image_hosts"`             // 允许加载图片的附加域名
	Senders         []string          `json:"senders"`                 // 邮件来源的精确发件地址
	Views           map[string]string `json:"views"`                   // 仅兼容已保存的来源清单，不向 MCP 提供点击选择器
	MaxFetch        int               `json:"max_fetch"`               // 跟进链接的数量上限
}

// Merchant 人工确认的商家身份、域名及推广规则。
type Merchant struct {
	ID            string              `json:"id"`                       // 记录标识
	Name          string              `json:"name"`                     // 展示名称
	Hosts         []string            `json:"hosts"`                    // 允许访问的域名
	Aliases       []string            `json:"aliases"`                  // 商家别名
	ForumAccounts map[string][]string `json:"forum_accounts"`           // 按论坛归组的已确认商家账号
	Affiliate     *AffiliateRule      `json:"affiliate"`                // 经样例验证的推广规则
	ProductParams []string            `json:"product_params,omitempty"` // 商家公开商品标识参数，按优先级排列
	PublicParams  []string            `json:"public_params,omitempty"`  // 邮件允许保留的其他公开结算参数
	PreviousIDs   []string            `json:"-"`                        // 合并前的商家键，供匹配历史活动
}

// AffiliateRule 仅对能复现已确认样例的商品链接应用的替换规则。
type AffiliateRule = model.AffiliateRule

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
	// 兼容带 BOM 的导出文件，拒绝拼错的字段和尾随对象，避免整份替换时静默丢配置。
	var settings Settings
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		return Settings{}, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return Settings{}, fmt.Errorf("只允许一个 JSON 对象")
	}
	// 缺失或 null 不能清空来源。旧版商家字段只在迁移时使用。
	if settings.Sources == nil {
		return Settings{}, fmt.Errorf("必须包含 sources 数组")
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
	// 先校验文件内部的商家 ID 和域名归属；与库中已登记商家的冲突留给 ReplaceRegistry 在事务中检查。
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
		// 只接受公开商品及结算参数名，不能借助导入放行个性化追踪参数。
		for _, key := range slices.Concat(merchant.ProductParams, merchant.PublicParams) {
			if !mailParam.MatchString(key) || privateParam.MatchString(key) {
				return fmt.Errorf("invalid public product parameter for %s", merchant.ID)
			}
		}
		for _, host := range merchant.Hosts {
			if !validHost(host) || (owners[host] != "" && owners[host] != merchant.ID) {
				return fmt.Errorf("invalid or shared merchant host %q", host)
			}
			owners[host] = merchant.ID
		}
		if merchant.Affiliate != nil {
			// 用公开列表的同一套改写逻辑回放确认样例，不能仅凭参数名推断推广规则正确。
			rule := merchant.Affiliate
			got, replaced := merchant.PurchaseLink(rule.ExampleProduct)
			want, valid := publicURL(rule.ExampleResult)
			if !replaced || !valid || canonicalURL(got) != canonicalURL(want.String()) {
				return fmt.Errorf("affiliate rule for %q must reproduce its confirmed example", merchant.ID)
			}
		}
	}
	// 旧版 merchant 外键只允许引用同一份旧清单；新版按管理员指定的来源识别。
	ids := make(map[string]bool, len(settings.Sources))
	campaigns := map[string]string{}
	for _, source := range settings.Sources {
		parsed, valid := publicURL(source.URL)
		if !validID(source.ID) || strings.TrimSpace(source.Name) == "" || ids[source.ID] || (!valid && source.Kind != "email") || source.MaxFetch < 0 || source.MaxFetch > 4 {
			return fmt.Errorf("invalid or duplicate source %q", source.ID)
		}
		ids[source.ID] = true
		// 只允许明确绑定商家的浏览器来源授权匿名试券，不能由公共论坛或 Skill 自行开启。
		if source.Kind == "page" && source.Forum != "" || source.OfficialHost != "" && (!validHost(source.OfficialHost) || source.Merchant != "" || source.Forum != "" || source.Kind == "forum" || source.OfficialHost == "t.me") {
			return fmt.Errorf("invalid official_host for %s", source.ID)
		}
		if source.Cart && (!source.Browser || source.Kind == "email" || source.Kind == "forum" || source.Forum != "" ||
			source.Kind != "page" && source.Merchant == "" && source.OfficialHost == "") {
			return fmt.Errorf("cart requires a merchant browser source: %s", source.ID)
		}
		if name := source.CampaignName; name != "" {
			// 固定活动名会影响所有引用这张专页的证据，同一地址不能有两个归并目标。
			key := canonicalURL(source.URL)
			if source.Kind != "page" || name != strings.TrimSpace(name) || len(name) > 160 || campaigns[key] != "" && campaigns[key] != name {
				return fmt.Errorf("invalid or conflicting campaign_name for %s", source.ID)
			}
			campaigns[key] = name
		}
		if source.IndexURL != "" {
			// 索引是 RSS 的补漏入口，沿用来源授权，不能通过额外 URL 扩大访问范围。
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
		// 工作流最终作为 Skill 发送。旧 views 字段仍可往返导入，但不会自动触发浏览器操作。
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
			// 邮件走独立的发件人白名单和收件服务器认证，不走网页 URL 校验。
			if source.URL != "" || source.ItemSelector != "" || source.ContentSelector != "" {
				return fmt.Errorf("%s: 邮件来源不使用 URL 或 CSS 选择器", source.ID)
			}
			if _, ok := merchants[source.Merchant]; source.Merchant != "" && !ok || len(source.Senders) == 0 {
				return fmt.Errorf("email source %s needs valid senders", source.ID)
			}
			for _, sender := range source.Senders {
				name, domain, ok := strings.Cut(sender, "@")
				if !ok || name == "" || sender != strings.ToLower(sender) || strings.ContainsAny(name, "* \t\r\n") || !validHost(domain) {
					return fmt.Errorf("email source %s requires exact lowercase sender addresses", source.ID)
				}
				if source.OfficialHost == "" && source.Merchant == "" && !strings.HasSuffix(source.Senders[0], "@"+domain) {
					return fmt.Errorf("email source %s needs official_host for multiple sender domains", source.ID)
				}
			}
			continue
		}
		// Telegram 入口归 t.me，其余绑定商家的网页入口及跳转目标必须属于该商家。
		switch source.Kind {
		case "rss", "page", "forum", "telegram":
		default:
			return fmt.Errorf("invalid kind for source %q", source.ID)
		}
		if source.Kind == "telegram" && (parsed.Hostname() != "t.me" ||
			!strings.HasPrefix(parsed.Path, "/s/")) {
			return fmt.Errorf("source %q needs a public Telegram channel", source.ID)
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
		// 在替换清单前拒绝无效 CSS，避免定时采集时才发现选择器不可用。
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
	// 显式间隔优先；官网和商家订阅默认跟随上新，其余入口可以更频繁地积累候选。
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

var publicHostname = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

/*
validHost
@Description 拒绝 IP、非小写域名和含 URL 分隔符的主机名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param host string 待校验的域名
@Return valid bool 是否符合主机名约束
*/
func validHost(host string) bool {
	return len(host) <= 253 && publicHostname.MatchString(host) &&
		!slices.ContainsFunc([]string{".localhost", ".local", ".internal", ".home.arpa", ".lan", ".onion"}, func(suffix string) bool {
			return strings.HasSuffix(host, suffix)
		})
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
	// 此处只校验地址格式。来源授权由调用方判断，实际拨号时还要检查 DNS 返回的 IP。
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
sameEvidenceURL
@Description 只允许 HTTPS 根目录隐含的斜杠差异，保留查询字符串、片段和其他路径的原始拼写。
@Create OpenCode 2026-12-14
@Param observed string 已观察地址
@Param cited string 模型引用地址
@Return same bool 是否为同一证据
*/
func sameEvidenceURL(observed, cited string) bool {
	if observed == cited {
		return true
	}
	// 不用 canonicalURL：签名参数顺序和 SPA 片段均可能影响证据内容。
	if len(observed) > len(cited) {
		observed, cited = cited, observed
	}
	if len(cited) != len(observed)+1 || !strings.HasPrefix(observed, "https://") {
		return false
	}
	i := strings.IndexAny(observed[len("https://"):], "/?#")
	if i < 0 {
		return cited == observed+"/"
	}
	i += len("https://")
	return observed[i] != '/' && cited == observed[:i]+"/"+observed[i:]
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
	// 比较证据地址时忽略锚点和查询参数的排列顺序，保留 pid 等决定商品身份的值。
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
	// 任何条件不满足都返回原始地址。推广参数不能覆盖商品、账期、地区或券码等结算信息。
	rule := merchant.Affiliate
	target, valid := publicURL(original)
	if !valid || rule == nil || !slices.Contains(merchant.Hosts, target.Hostname()) ||
		rule.Parameter == "" || rule.Value == "" || (rule.ProductParam == "" && rule.ProductPath == "") ||
		rule.ProductPath == "/" || strings.EqualFold(rule.ProductParam, rule.Parameter) ||
		merchant.protectedParam(rule.Parameter) {
		return original, false
	}
	// 只改写命中商品特征的链接，不将普通官网首页或公告页变成推广入口。
	values, err := url.ParseQuery(target.RawQuery)
	if err != nil || (rule.ProductParam != "" && values.Get(rule.ProductParam) == "") ||
		(rule.ProductPath != "" && target.Path != rule.ProductPath &&
			!strings.HasPrefix(target.Path, strings.TrimRight(rule.ProductPath, "/")+"/")) {
		return original, false
	}
	if rule.WrapperURL != "" {
		// 跳转型规则把去掉旧推广参数的原商品地址作为目标，不能再同时替换商品路径。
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
		// 直链型规则只允许改站内路径，保留原主机与其余商品参数。
		if !strings.HasPrefix(rule.TargetPath, "/") || strings.ContainsAny(rule.TargetPath, "?#\\") {
			return original, false
		}
		target.Path, target.RawPath = rule.TargetPath, ""
	}
	values.Set(rule.Parameter, rule.Value)
	target.RawQuery = values.Encode()
	return target.String(), true
}
