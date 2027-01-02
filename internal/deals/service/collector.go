package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

const (
	maxSourceBytes = 2 << 20
	maxTextRunes   = 16000
	maxLinks       = 100
	browserUA      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"
)

// sourceItem 尚未持久化的单条订阅、帖子、消息或套餐。
type sourceItem struct {
	ID          string         // 记录标识
	Title       string         // 活动或条目标题
	Author      string         // 原文发布账号
	PublishedAt time.Time      // 原文发布时间
	Document    model.Document // 本次采集的原文快照
}

var (
	textLink    = regexp.MustCompile(`https://[^\s<>"'\x60]+`)
	nonPublicIP = []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("64:ff9b::/96"),
	}
)

/*
publicHTTPClient
@Description 禁用代理，校验 DNS 解析结果后直接连接公网上的目标 IP。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return client *http.Client 仅连接公网的 HTTP 客户端
*/
func publicHTTPClient() *http.Client {
	// 公网来源不走环境代理，保证实际连接经过下方 IP 检查。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		// 逐个检查解析结果，直接拨已检查的 IP，避免连接阶段再次解析到不同地址。
		dialer := net.Dialer{Timeout: 5 * time.Second}
		var lastErr error = errors.New("no public address")
		for _, address := range addresses {
			ip := address.Unmap()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || slices.ContainsFunc(nonPublicIP, func(prefix netip.Prefix) bool {
				return prefix.Contains(ip)
			}) {
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return &http.Client{Transport: transport, Timeout: 15 * time.Second}
}

// collector 通过可替换的 HTTP 客户端读取公开来源。
type collector struct {
	client *http.Client // 访问服务的客户端
}

/*
fetch
@Description 限制入口和每次重定向的域名、路径、响应大小及超时。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param rawURL string 目标地址
@Param hosts []string 允许访问的域名集合
@Return data []byte 响应正文
@Return target *url.URL 校验后的目标地址
@Return err error 失败原因，成功为 nil
*/
func (c collector) fetch(ctx context.Context, rawURL string, hosts []string) ([]byte, *url.URL, error) {
	// 来源域名授权与页面用途分别校验；已登记域名上的登录、退订、购物车也不能作为普通采集页。
	initial, valid := publicURL(rawURL)
	if !valid || !slices.Contains(hosts, initial.Hostname()) {
		return nil, nil, errors.New("URL outside configured hosts")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, initial.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	// 不同来源并发共享 Transport，但重定向检查必须绑定本次调用的域名集合。
	client := *c.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		target, valid := publicURL(req.URL.String())
		if len(via) >= 4 || !valid || !slices.Contains(hosts, target.Hostname()) {
			return errors.New("redirect outside configured hosts")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// 多读一个字节区分刚好达到上限和被截断的内容，避免残缺页面被当作完整证据。
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxSourceBytes {
		return nil, nil, errors.New("source exceeds size limit")
	}
	return data, resp.Request.URL, nil
}

/*
fetchPublic
@Description 访问任意公开 HTTPS 地址并校验每跳重定向，专用于活动监控链接的指纹复查。
@Create Antigravity 2027-01-02
@Param ctx context.Context 请求上下文和取消信号
@Param rawURL string 目标地址
@Return data []byte 响应正文
@Return target *url.URL 校验后的最终地址
@Return err error 失败原因，成功为 nil
*/
func (c collector) fetchPublic(ctx context.Context, rawURL string) ([]byte, *url.URL, error) {
	initial, valid := publicURL(rawURL)
	if !valid {
		return nil, nil, errors.New("non-public URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, initial.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	client := *c.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if _, ok := publicURL(req.URL.String()); len(via) >= 4 || !ok {
			return errors.New("redirect to non-public URL")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxSourceBytes {
		return nil, nil, errors.New("source exceeds size limit")
	}
	return data, resp.Request.URL, nil
}

/*
items
@Description 官网抓取整页快照，订阅统一读 RSS/Atom，频道按 Telegram 游标读取。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param cursor string 上次成功轮询的游标
@Return items []sourceItem 解析成功的候选条目
@Return cursor string 本轮成功后可提交的游标
@Return err error 失败原因，成功为 nil
@Modify description 官网来源同样由 Go 抓取，供后续内容变化检测。
*/
func (c collector) items(ctx context.Context, source Source, cursor string) ([]sourceItem, string, error) {
	data, base, err := c.fetch(ctx, source.URL, source.allowedHosts())
	if err != nil {
		return nil, cursor, err
	}
	// 官网只产出一个入口条目，内容未变化时由调用方按哈希跳过保存。
	if source.Kind == "page" {
		item, err := pageItem(source, data, base)
		if err != nil {
			return nil, cursor, err
		}
		return []sourceItem{item}, cursor, nil
	}
	// RSS 只保存首次出现的条目；Telegram 用旧游标决定是否向前翻页。
	switch source.Kind {
	case "rss":
		items, err := feedItems(data, base, source.Categories)
		return items, firstItemID(items, cursor), err
	case "telegram":
		return c.telegram(ctx, source, data, base, cursor)
	default:
		return nil, cursor, errors.New("unsupported feed source")
	}
}

/*
pageItem
@Description 按内容选择器提取官网正文、链接和图片，供变化检测计算指纹。
@Create OpenCode 2026-12-21
@Param source Source 官网来源配置
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Return item sourceItem 入口条目及页面快照
@Return err error 解析失败原因
*/
func pageItem(source Source, data []byte, base *url.URL) (sourceItem, error) {
	document, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return sourceItem{}, err
	}
	// 优先检测正文区域；配置的选择器失效时退回整页，避免因改版漏掉后续变动。
	selection := document.Find("body")
	for _, selector := range []string{source.ContentSelector, source.ItemSelector} {
		if selector == "" {
			continue
		}
		if found := document.Find(selector); found.Length() > 0 {
			selection = found
			break
		}
	}
	return sourceItem{ID: "discover", Title: source.Name, Document: makeDocument(base, "", selection)}, nil
}

/*
firstItemID
@Description 优先使用最新条目 ID，空结果保留原游标。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param items []sourceItem 已解析的条目
@Param fallback string 无可用标识时的备选值
@Return id string 最新条目标识或原游标
*/
func firstItemID(items []sourceItem, fallback string) string {
	if len(items) == 0 {
		return fallback
	}
	return items[0].ID
}

// feedLink 兼容 RSS 文本链接和 Atom 属性链接。
type feedLink struct {
	Text string `xml:",chardata"` // RSS 链接正文
	Href string `xml:"href,attr"` // Atom 链接地址
	Rel  string `xml:"rel,attr"`  // 链接关系类型
}

// feedCategory 兼容 RSS 文本分类和 Atom term 属性。
type feedCategory struct {
	Term string `xml:"term,attr"` // Atom 分类标识
	Text string `xml:",chardata"` // RSS 分类正文
}

// feedEntry 归一化前的 RSS 或 Atom 条目。
type feedEntry struct {
	ID          string         `xml:"id"`          // 记录标识
	GUID        string         `xml:"guid"`        // RSS 条目唯一标识
	Links       []feedLink     `xml:"link"`        // 正文中可追溯的链接
	Title       string         `xml:"title"`       // 活动或条目标题
	Description string         `xml:"description"` // RSS 摘要
	Summary     string         `xml:"summary"`     // Atom 摘要
	Content     string         `xml:"content"`     // Atom 正文
	Encoded     string         `xml:"encoded"`     // RSS 扩展正文
	Categories  []feedCategory `xml:"category"`    // RSS 或 Atom 条目分类
	Creator     string         `xml:"creator"`     // RSS 创建者
	Author      string         `xml:"author>name"` // 原文发布账号
	PubDate     string         `xml:"pubDate"`     // RSS 发布日期原文
	Published   string         `xml:"published"`   // Atom 发布日期原文
}

/*
feedCategoryFilter
@Description 将配置的分类白名单规范化为小写集合，空配置返回 nil 表示不过滤。
@Create OpenCode 2026-12-22
@Param categories []string 来源配置的分类白名单
@Return allowed map[string]bool 规范化后的白名单
*/
func feedCategoryFilter(categories []string) map[string]bool {
	if len(categories) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(categories))
	for _, category := range categories {
		if category = strings.ToLower(strings.TrimSpace(category)); category != "" {
			allowed[category] = true
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	return allowed
}

/*
feedCategoryAllowed
@Description 判断条目的 RSS 文本分类或 Atom term 是否命中白名单。
@Create OpenCode 2026-12-22
@Param categories []feedCategory 条目的分类列表
@Param allowed map[string]bool 规范化后的白名单，nil 表示不过滤
@Return ok bool 是否保留该条目
*/
func feedCategoryAllowed(categories []feedCategory, allowed map[string]bool) bool {
	if allowed == nil {
		return true
	}
	for _, category := range categories {
		value := strings.ToLower(firstText(strings.TrimSpace(category.Term), strings.TrimSpace(category.Text)))
		if allowed[value] {
			return true
		}
	}
	return false
}

/*
feedItems
@Description 解析 RSS 和 Atom，按可选分类白名单过滤并保留发布时间。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param categories []string 条目分类白名单，空配置不过滤
@Return items []sourceItem 解析成功的候选条目
@Return err error 失败原因，成功为 nil
@Modify description 支持来源分类白名单过滤。
*/
func feedItems(data []byte, base *url.URL, categories []string) ([]sourceItem, error) {
	// 两种订阅格式共用条目解析逻辑，根节点用于排除错误页。
	var feed struct {
		XMLName xml.Name    // rss 或 feed
		Items   []feedEntry `xml:"channel>item"` // RSS 条目
		Entries []feedEntry `xml:"entry"`        // Atom 条目
	}
	if err := xml.Unmarshal(data, &feed); err != nil {
		return nil, err
	}
	if feed.XMLName.Local != "rss" && feed.XMLName.Local != "feed" {
		return nil, errors.New("not an RSS or Atom feed")
	}
	allowed := feedCategoryFilter(categories)
	items := make([]sourceItem, 0)
	for _, entry := range append(feed.Items, feed.Entries...) {
		// 白名单只匹配条目级分类，频道级分类不是帖子版块。
		if !feedCategoryAllowed(entry.Categories, allowed) {
			continue
		}
		// Atom 的 self 等链接可能指向订阅自身；只接受正文链接。
		var link string
		for _, candidate := range entry.Links {
			if candidate.Rel == "" || candidate.Rel == "alternate" {
				link = resolveLink(base, firstText(candidate.Href, strings.TrimSpace(candidate.Text)))
				if link != "" {
					break
				}
			}
		}
		// 有的订阅只在 GUID/Atom ID 中提供原文地址。
		link = firstText(link, entry.GUID, entry.ID)
		parsed, valid := publicURL(link)
		if !valid {
			continue
		}
		// 优先取内嵌全文，缺失时使用摘要。相对链接以文章地址而非订阅地址解析。
		body := firstText(entry.Encoded, entry.Content, entry.Description, entry.Summary)
		document, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		title := strings.TrimSpace(html.UnescapeString(entry.Title))
		content := makeDocument(parsed, title, document.Find("body"))
		items = append(items, sourceItem{
			ID: firstText(entry.GUID, entry.ID, canonicalURL(link)), Title: title, Author: firstText(entry.Creator, entry.Author),
			PublishedAt: parseDate(firstText(entry.Published, entry.PubDate)), Document: content,
		})
	}
	return items, nil
}

/*
telegram
@Description 读取公开频道的消息和海报，按消息 ID 回溯至上次游标。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param cursor string 上次成功轮询的游标
@Return items []sourceItem 解析成功的候选条目
@Return cursor string 本轮最新消息 ID
@Return err error 失败原因，成功为 nil
@Modify description 按来源配置选择消息容器及正文。
*/
func (c collector) telegram(ctx context.Context, source Source, data []byte, base *url.URL, cursor string) ([]sourceItem, string, error) {
	var items []sourceItem
	channel := strings.TrimPrefix(strings.TrimRight(base.Path, "/"), "/s/")
	// 首次只读首页。后续最多向前补三页，游标始终指向首页最新消息。
	newCursor := cursor
	for pageNumber := 0; pageNumber < 3; pageNumber++ {
		page, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
		if err != nil {
			return nil, cursor, err
		}
		messages := page.Find(firstText(source.ItemSelector, ".tgme_widget_message[data-post]"))
		if messages.Length() == 0 && pageNumber == 0 {
			return nil, cursor, errors.New("Telegram channel has no readable preview")
		}
		// 当前页倒序读完再判断是否继续翻页，让旧消息的内容编辑也能进入哈希比较。
		reachedCursor := cursor == ""
		for index := messages.Length() - 1; index >= 0; index-- {
			message := messages.Eq(index)
			id := message.AttrOr("data-post", "")
			handle, number, ok := strings.Cut(id, "/")
			if !ok || !strings.EqualFold(channel, handle) || strings.Trim(number, "0123456789") != "" || number == "" {
				continue
			}
			if pageNumber == 0 && index == messages.Length()-1 {
				newCursor = id
			}
			reachedCursor = reachedCursor || strings.EqualFold(id, cursor)
			content := message.Find(firstText(source.ContentSelector, ".tgme_widget_message_text, .tgme_widget_message_photo_wrap"))
			if content.Length() == 0 {
				continue
			}
			link, _ := url.Parse("https://t.me/" + id)
			items = append(items, sourceItem{
				ID: id, PublishedAt: parseDate(message.Find("time").AttrOr("datetime", "")),
				Document: makeDocument(link, "", content),
			})
		}
		// 只使用站内数字分页参数。中途失败返回已读消息和旧游标，下轮从同一位置补采。
		before := page.Find("a[data-before]").First().AttrOr("data-before", "")
		if reachedCursor || before == "" || strings.Trim(before, "0123456789") != "" || pageNumber == 2 {
			break
		}
		next := *base
		next.RawQuery = url.Values{"before": {before}}.Encode()
		data, base, err = c.fetch(ctx, next.String(), source.allowedHosts())
		if err != nil {
			return items, cursor, err
		}
	}
	return items, newCursor, nil
}

/*
makeDocument
@Description 从选中区域移除导航和脚本，保留可引用的正文、链接和图片。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param title string 来源给出的标题
@Param selection *goquery.Selection 提取范围内的 HTML 节点
@Return doc model.Document 可引用的证据快照
*/
func makeDocument(base *url.URL, title string, selection *goquery.Selection) model.Document {
	// 在副本上去掉非正文节点，避免影响调用方随后读取原页面的作者、时间等信息。
	selection = selection.Clone()
	selection.Find("script, style, noscript, svg, nav, footer, .visually-hidden").Remove()
	var text strings.Builder
	for _, node := range selection.Nodes {
		writeText(&text, node)
	}
	content := limitText(strings.TrimSpace(title+"\n"+text.String()), maxTextRunes)
	// 超链接和裸链接共用去重集合。这份列表也是后续验证购买地址、重建访问路径的依据。
	links := make([]string, 0)
	add := func(raw string) {
		link := resolveLink(base, raw)
		if link != "" && !slices.Contains(links, link) && len(links) < maxLinks {
			links = append(links, link)
		}
	}
	// 保存链接附近的标题，让同页多个相同文案的购买按钮仍能关联到各自套餐。
	labels := map[string]string{}
	selection.Find("a[href]").Each(func(_ int, anchor *goquery.Selection) {
		raw := anchor.AttrOr("href", "")
		add(raw)
		if link := resolveLink(base, raw); link != "" && len(labels) < maxLinks {
			labels[link] = limitText(strings.TrimSpace(anchor.Text()+" "+anchor.Parent().Find("h2,h3,h4").First().Text()), 100)
		}
	})
	for _, link := range textLink.FindAllString(content, maxLinks) {
		add(strings.TrimRight(link, ").,!?；，。]"))
	}
	// 同时识别普通图片、懒加载地址和 Telegram 背景海报，保持页面顺序供模型按编号引用。
	var images []string
	selection.Find("img,.tgme_widget_message_photo_wrap").AddBackFiltered(".tgme_widget_message_photo_wrap").Each(func(_ int, n *goquery.Selection) {
		raw := firstText(n.AttrOr("data-src", ""), n.AttrOr("src", ""))
		if m := cssImage.FindStringSubmatch(n.AttrOr("style", "")); len(m) > 1 {
			raw = m[1]
		}
		if link := resolveLink(base, raw); link != "" && len(images) < 3 && !slices.Contains(images, link) {
			images = append(images, link)
		}
	})
	return model.Document{URL: base.String(), Text: content, Links: links, Labels: labels, Images: images}
}

var cssImage = regexp.MustCompile(`url\(['"]?(https://[^'")]+)`)

/*
writeText
@Description 按 HTML 节点递归提取文字，保留段落与表格行的分隔。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param out *strings.Builder 正文写入缓冲区
@Param node *html.Node 当前 HTML 节点
*/
func writeText(out *strings.Builder, node *html.Node) {
	// 块级元素保留行界，行内元素之间留空格，避免相邻数字与货币单位粘连。
	if node.Type == html.TextNode {
		out.WriteString(node.Data)
	}
	switch node.Data {
	case "br", "p", "div", "li", "section", "tr", "h1", "h2", "h3":
		out.WriteByte('\n')
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		writeText(out, child)
	}
	if node.Type == html.ElementNode {
		out.WriteByte(' ')
	}
}

/*
resolveLink
@Description 将相对链接解析为公开 HTTPS 地址，忽略页内锚点。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param raw string 原始地址
@Return url string 可用的绝对链接，无法解析时为空
*/
func resolveLink(base *url.URL, raw string) string {
	// 页内锚点不构成新的证据入口；相对地址必须先补全再做 HTTPS 格式校验。
	if raw == "" || strings.HasPrefix(raw, "#") {
		return ""
	}
	link, err := base.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	parsed, valid := publicURL(link.String())
	if !valid {
		return ""
	}
	return parsed.String()
}

/*
parseDate
@Description 按常见订阅日期格式解析并转换为 UTC，不从路径猜测日期。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param raw string 来源日期原文
@Return at time.Time UTC 发布时间，解析失败为零值
*/
func parseDate(raw string) time.Time {
	for _, format := range []string{time.RFC3339, time.RFC1123Z, time.RFC1123, time.RFC822Z} {
		if parsed, err := time.Parse(format, strings.TrimSpace(raw)); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

/*
firstText
@Description 依次选择第一个非空字符串。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param values ...string 按优先级排列的文本
@Return text string 首个非空值或空字符串
*/
func firstText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

/*
limitText
@Description 按 Unicode 字符数截取文本，避免截断多字节字符。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param value string 原始文本
@Param size int 最大字符数
@Return value string 处理后的文本
*/
func limitText(value string, size int) string {
	// range 返回字符起点的字节偏移，按字符计数后切片不会截断中文或表情。
	for index := range value {
		if size == 0 {
			return value[:index]
		}
		size--
	}
	return value
}
