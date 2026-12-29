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

// pageBudget 是单批共享的默认页面预算及上限。
const pageBudget = 64

// Settings 是 sources.json 的完整导入/导出格式，不包含邮箱凭据和模型密钥。
type Settings struct {
	Sources   []Source   `json:"sources"`             // 关联来源列表
	Merchants []Merchant `json:"merchants,omitempty"` // 兼容历史清单；导出时不包含商家
}

// Source 一条发现入口及其提取和访问约束。
type Source struct {
	ID              string   `json:"id"`                         // 记录标识
	Name            string   `json:"name"`                       // 展示名称
	Kind            string   `json:"kind"`                       // 来源类别
	URL             string   `json:"url"`                        // 公开来源链接
	Merchant        string   `json:"merchant,omitempty"`         // 兼容旧清单；新清单加载后按域名解析
	OfficialHost    string   `json:"official_host,omitempty"`    // 经管理员确认的渠道官网；独立于采集域名
	Forum           string   `json:"forum,omitempty"`            // 跨订阅共用的论坛标识
	Categories      []string `json:"categories,omitempty"`       // RSS/Atom 条目分类白名单，空配置不过滤
	Hosts           []string `json:"hosts,omitempty"`            // 允许访问的域名
	Interval        string   `json:"interval,omitempty"`         // 独立轮询时长
	ContentSelector string   `json:"content_selector,omitempty"` // 商品区域或单条 Telegram 内容
	ItemSelector    string   `json:"item_selector,omitempty"`    // 区域内的套餐卡、列表链接或 Telegram 消息容器
	Workflow        string   `json:"workflow"`                   // 运营者维护的来源 Skill 正文
	CampaignName    string   `json:"campaign_name,omitempty"`    // 单活动官网页的固定名称，跨来源引用该页时共用
	Images          []string `json:"image_hosts,omitempty"`      // 允许加载图片的附加域名
	Senders         []string `json:"senders,omitempty"`          // 邮件来源的精确发件地址
	MaxFetch        int      `json:"max_fetch,omitempty"`        // 跟进链接的数量上限
}

// legacySourceFields 是旧版本导出文件中已废弃的来源字段，仅在导入时忽略。
var legacySourceFields = []string{"index_url", "browser", "cart", "views"}

/*
UnmarshalJSON
@Description 解码来源并忽略历史清单中的废弃字段，其余未知字段仍严格拒绝。
@Create OpenCode 2026-12-22
@Param data []byte 来源对象的 JSON 原文
@Return err error 解码错误
*/
func (source *Source) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	// 删除已废弃字段后再走严格解码，确保旧导出文件可用且拼错字段仍会报错。
	for _, field := range legacySourceFields {
		delete(fields, field)
	}
	clean, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	type plain Source
	decoder := json.NewDecoder(bytes.NewReader(clean))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(source))
}

// Merchant 人工确认的商家身份、域名及推广规则。
type Merchant struct {
	ID            string              `json:"id"`                       // 记录标识
	Name          string              `json:"name"`                     // 展示名称
	Hosts         []string            `json:"hosts"`                    // 允许访问的域名
	Aliases       []string            `json:"aliases"`                  // 商家别名
	ForumAccounts map[string][]string `json:"forum_accounts"`           // 按论坛归组的已确认商家账号
	Affiliate     *AffiliateRule      `json:"affiliate"`                // 模型使用的推广规则
	ProductParams []string            `json:"product_params,omitempty"` // 商家公开商品标识参数，按优先级排列
	PublicParams  []string            `json:"public_params,omitempty"`  // 邮件允许保留的其他公开结算参数
	PreviousIDs   []string            `json:"-"`                        // 合并前的商家键，供匹配历史活动
}

// AffiliateRule 商家推广入口和自然语言替换规则。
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
	if err := settings.validate(); err != nil {
		return Settings{}, err
	}
	return settings.normalize(), nil
}

/*
normalize
@Description 清理来源中不适用于当前类型的旧配置值，避免再次存储或导出。
@Create OpenCode 2026-12-22
@Return settings Settings 规范化后的设置副本
*/
func (settings Settings) normalize() Settings {
	sources := slices.Clone(settings.Sources)
	for i := range sources {
		// RSS/Atom 直接解析订阅全文，不使用旧的正文或列表选择器。
		if sources[i].Kind == "rss" || sources[i].Kind == "forum" {
			sources[i].ContentSelector, sources[i].ItemSelector = "", ""
		}
	}
	settings.Sources = sources
	return settings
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
		if err := merchant.validate(); err != nil {
			return err
		}
		if _, exists := merchants[merchant.ID]; exists {
			return fmt.Errorf("duplicate merchant %q", merchant.ID)
		}
		merchants[merchant.ID] = merchant
		for _, host := range merchant.Hosts {
			if owners[host] != "" && owners[host] != merchant.ID {
				return fmt.Errorf("invalid or shared merchant host %q", host)
			}
			owners[host] = merchant.ID
		}
	}
	// 旧版 merchant 外键只允许引用同一份旧清单；新版按管理员指定的来源识别。
	ids := make(map[string]bool, len(settings.Sources))
	campaigns := map[string]string{}
	for _, source := range settings.Sources {
		if !validID(source.ID) || strings.TrimSpace(source.Name) == "" || ids[source.ID] {
			return fmt.Errorf("invalid or duplicate source %q", source.ID)
		}
		ids[source.ID] = true
		if err := source.validateAuthority(); err != nil {
			return err
		}
		if err := source.validateWorkflow(); err != nil {
			return err
		}
		if name := source.CampaignName; name != "" {
			// 固定活动名会影响所有引用这张专页的证据，同一地址不能有两个归并目标。
			key := canonicalURL(source.URL)
			if source.Kind != "page" || name != strings.TrimSpace(name) || len(name) > 160 || campaigns[key] != "" && campaigns[key] != name {
				return fmt.Errorf("invalid or conflicting campaign_name for %s", source.ID)
			}
			campaigns[key] = name
		}
		merchant := merchants[source.Merchant]
		if source.Kind == "email" {
			if err := source.validateMail(merchant); err != nil {
				return err
			}
		} else if err := source.validateWeb(merchant); err != nil {
			return err
		}
	}
	return nil
}

/*
validate
@Description 后台和旧清单共用商家资料校验，校验推广入口和文字说明。
@Create OpenCode 2026-12-14
@Return err error 无效的身份、公开参数或推广规则
*/
func (m Merchant) validate() error {
	if !validID(m.ID) || strings.TrimSpace(m.Name) == "" || len(m.Hosts) == 0 {
		return fmt.Errorf("merchant requires id, name and hosts")
	}
	for _, host := range m.Hosts {
		if !ValidHost(host) {
			return fmt.Errorf("invalid or shared merchant host %q", host)
		}
	}
	// 不能借助导入放行个性化追踪参数。
	for _, key := range slices.Concat(m.ProductParams, m.PublicParams) {
		if !productParamName.MatchString(key) || privateParam.MatchString(key) {
			return fmt.Errorf("invalid public product parameter for %s", m.ID)
		}
	}
	if rule := m.Affiliate; rule != nil {
		if _, ok := publicURL(rule.URL); !ok || len([]rune(rule.Rule)) > 4000 || strings.TrimSpace(rule.Rule) == "" {
			return fmt.Errorf("商家 %s 需要有效的 AFF 链接及替换说明", m.ID)
		}
	}
	return nil
}

/*
validateAuthority
@Description 区分社区和官方渠道，拒绝相互冲突的归属。
@Create OpenCode 2026-12-14
@Return err error 授权冲突
*/
func (s Source) validateAuthority() error {
	community := s.Kind == "forum" || s.Forum != ""
	host := s.OfficialHost
	if s.Kind == "page" && community || host != "" && (community || s.Merchant != "" || host == "t.me" || !ValidHost(host)) {
		return fmt.Errorf("invalid official_host for %s", s.ID)
	}
	return nil
}

/*
validateWorkflow
@Description 核对采集预算、轮询间隔及图片域名约束。
@Create OpenCode 2026-12-14
@Return err error 采集配置错误
*/
func (source Source) validateWorkflow() error {
	if source.MaxFetch < 0 || source.MaxFetch > pageBudget {
		return fmt.Errorf("source %q max_fetch must be between 0 and %d", source.ID, pageBudget)
	}
	if source.Interval != "" {
		interval, err := time.ParseDuration(source.Interval)
		if err != nil || interval < time.Minute {
			return fmt.Errorf("source %q interval must be at least one minute", source.ID)
		}
	}
	for _, host := range slices.Concat(source.Images, source.Hosts) {
		if !ValidHost(host) {
			return fmt.Errorf("invalid host %q for source %q", host, source.ID)
		}
	}
	// 工作流最终作为 Skill 发送，限制正文长度避免超出模型上下文。
	if len(source.Workflow) > 16000 {
		return fmt.Errorf("workflow too large for %s", source.ID)
	}
	return nil
}

/*
validateMail
@Description 邮件只允许精确的发件人地址，跨域发信需明确指定商家。
@Create OpenCode 2026-12-14
@Param merchant Merchant 旧清单引用的商家，未绑定时为零值
@Return err error 发件人或邮件来源配置错误
*/
func (source Source) validateMail(merchant Merchant) error {
	// 邮件走独立的发件人白名单和收件服务器认证，不走网页 URL 校验。
	if source.URL != "" || source.ItemSelector != "" || source.ContentSelector != "" {
		return fmt.Errorf("%s: 邮件来源不使用 URL 或 CSS 选择器", source.ID)
	}
	if source.Merchant != "" && merchant.ID == "" || len(source.Senders) == 0 {
		return fmt.Errorf("email source %s needs valid senders", source.ID)
	}
	for _, sender := range source.Senders {
		name, domain, ok := strings.Cut(sender, "@")
		if !ok || name == "" || sender != strings.ToLower(sender) || strings.ContainsAny(name, "* \t\r\n") || !ValidHost(domain) {
			return fmt.Errorf("email source %s requires exact lowercase sender addresses", source.ID)
		}
		if source.OfficialHost == "" && source.Merchant == "" && !strings.HasSuffix(source.Senders[0], "@"+domain) {
			return fmt.Errorf("email source %s needs official_host for multiple sender domains", source.ID)
		}
	}
	return nil
}

/*
validateWeb
@Description 核对网页入口、商家归属和 CSS 选择器。
@Create OpenCode 2026-12-14
@Param merchant Merchant 旧清单引用的商家，未绑定时为零值
@Return err error 网页来源配置错误
*/
func (source Source) validateWeb(merchant Merchant) error {
	parsed, valid := publicURL(source.URL)
	if !valid {
		return fmt.Errorf("invalid or duplicate source %q", source.ID)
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
		if merchant.ID == "" || (source.Kind != "telegram" && !slices.Contains(merchant.Hosts, parsed.Hostname())) {
			return fmt.Errorf("source %q does not belong to its merchant", source.ID)
		}
		for _, host := range source.Hosts {
			if source.Kind != "telegram" && !slices.Contains(merchant.Hosts, host) {
				return fmt.Errorf("source %q redirects outside its merchant", source.ID)
			}
		}
	}
	// RSS 直接使用订阅内容，不再编译旧论坛正文选择器。
	if source.Kind == "forum" || source.Kind == "rss" {
		return nil
	}
	for _, selector := range []string{source.ContentSelector, source.ItemSelector} {
		if selector != "" {
			if _, err := cascadia.Compile(selector); err != nil {
				return fmt.Errorf("invalid selector %q for source %q: %w", selector, source.ID, err)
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

var productParamName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,24}$`)
var publicHostname = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

/*
ValidHost
@Description 拒绝 IP、非小写域名和含 URL 分隔符的主机名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param host string 待校验的域名
@Return valid bool 是否符合主机名约束
*/
func ValidHost(host string) bool {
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
		!ValidHost(strings.ToLower(parsed.Hostname())) {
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
