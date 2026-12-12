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
	topicID     = regexp.MustCompile(`(?:/post-|/discussion/)([0-9]+)`)
	textLink    = regexp.MustCompile(`https://[^\s<>"'\x60]+`)
	vpsMention  = regexp.MustCompile(`(?i)(vps|kvm|virtual server|virtuozzo|openvz|vds|cloud server|云服务器|虚拟服务器|小鸡|年付|三网|流量|机房|内存)`)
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
	initial, valid := publicURL(rawURL)
	if !valid || !slices.Contains(hosts, initial.Hostname()) || !verificationPage(initial) {
		return nil, nil, errors.New("URL outside configured hosts")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, initial.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	client := *c.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		target, valid := publicURL(req.URL.String())
		if len(via) >= 4 || !valid || !slices.Contains(hosts, target.Hostname()) || !verificationPage(target) {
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
@Description 按来源选择解析器，公告订阅可通过静态索引补齐漏项。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param cursor string 上次成功轮询的游标
@Return items []sourceItem 解析成功的候选条目
@Return cursor string 本轮成功后可提交的游标
@Return err error 失败原因，成功为 nil
*/
func (c collector) items(ctx context.Context, source Source, cursor string) ([]sourceItem, string, error) {
	data, base, err := c.fetch(ctx, source.URL, source.allowedHosts())
	if source.IndexURL != "" {
		// Prefer feed dates and fill gaps from the static index by URL, not by slug date.
		var items []sourceItem
		if err == nil {
			items, err = feedItems(data, base, source)
		}
		seen := map[string]bool{}
		for i := range items {
			items[i].ID = canonicalURL(items[i].Document.URL)
			seen[items[i].ID] = true
		}
		index, u, indexErr := c.fetch(ctx, source.IndexURL, source.allowedHosts())
		if indexErr == nil {
			var links []sourceItem
			links, indexErr = forumItems(index, u, source)
			for _, item := range links {
				if !seen[item.ID] {
					items = append(items, item)
				}
			}
		}
		if len(items) == 0 {
			return nil, cursor, errors.Join(err, indexErr)
		}
		return items, firstItemID(items, cursor), nil
	}
	if err != nil {
		return nil, cursor, err
	}
	switch source.Kind {
	case "rss":
		items, err := feedItems(data, base, source)
		return items, firstItemID(items, cursor), err
	case "telegram":
		return c.telegram(ctx, source, data, base, cursor)
	case "forum":
		items, err := forumItems(data, base, source)
		return items, firstItemID(items, cursor), err
	default:
		items, err := pageItems(data, base, source)
		return items, firstItemID(items, cursor), err
	}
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

// feedEntry 归一化前的 RSS 或 Atom 条目。
type feedEntry struct {
	ID          string     `xml:"id"`          // 记录标识
	GUID        string     `xml:"guid"`        // RSS 条目唯一标识
	Links       []feedLink `xml:"link"`        // 正文中可追溯的链接
	Title       string     `xml:"title"`       // 活动或条目标题
	Description string     `xml:"description"` // RSS 摘要
	Summary     string     `xml:"summary"`     // Atom 摘要
	Content     string     `xml:"content"`     // Atom 正文
	Encoded     string     `xml:"encoded"`     // RSS 扩展正文
	Categories  []string   `xml:"category"`    // 订阅分类
	Creator     string     `xml:"creator"`     // RSS 创建者
	Author      string     `xml:"author>name"` // 原文发布账号
	PubDate     string     `xml:"pubDate"`     // RSS 发布日期原文
	Published   string     `xml:"published"`   // Atom 发布日期原文
}

/*
feedItems
@Description 解析 RSS 和 Atom，过滤分类并保留来源声明的发布时间。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param source Source 当前来源配置
@Return items []sourceItem 解析成功的候选条目
@Return err error 失败原因，成功为 nil
*/
func feedItems(data []byte, base *url.URL, source Source) ([]sourceItem, error) {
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
	items := make([]sourceItem, 0)
	for _, entry := range append(feed.Items, feed.Entries...) {
		if len(source.Categories) > 0 && !slices.ContainsFunc(entry.Categories, func(category string) bool {
			return slices.Contains(source.Categories, strings.ToLower(strings.TrimSpace(category)))
		}) {
			continue
		}
		var link string
		for _, candidate := range entry.Links {
			if candidate.Rel == "" || candidate.Rel == "alternate" {
				link = resolveLink(base, firstText(candidate.Href, strings.TrimSpace(candidate.Text)))
				if link != "" {
					break
				}
			}
		}
		parsed, valid := publicURL(link)
		if !valid || !slices.Contains(source.allowedHosts(), parsed.Hostname()) {
			continue
		}
		body := firstText(entry.Encoded, entry.Content, entry.Description, entry.Summary)
		document, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		title := strings.TrimSpace(html.UnescapeString(entry.Title))
		content := makeDocument(parsed, title, document.Find("body"))
		if source.Forum != "" && !vpsMention.MatchString(content.Text) && len(content.Images) == 0 && !discountText.MatchString(content.Text) {
			continue
		}
		items = append(items, sourceItem{
			ID: itemID(link, firstText(entry.GUID, entry.ID)), Title: title, Author: firstText(entry.Creator, entry.Author),
			PublishedAt: parseDate(firstText(entry.Published, entry.PubDate)), Document: content,
		})
	}
	return items, nil
}

/*
forumItems
@Description 从主题列表或公告索引提取允许域名下的链接并去重。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param source Source 当前来源配置
@Return items []sourceItem 解析成功的候选条目
@Return err error 失败原因，成功为 nil
*/
func forumItems(data []byte, base *url.URL, source Source) ([]sourceItem, error) {
	page, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	items := make([]sourceItem, 0)
	seen := make(map[string]bool)
	page.Find(firstText(source.ItemSelector, `a[href*="/post-"], a[href*="/discussion/"]`)).Each(func(_ int, item *goquery.Selection) {
		href, _ := item.Attr("href")
		link := resolveLink(base, href)
		title := strings.TrimSpace(item.Text())
		target, valid := publicURL(link)
		if !valid || !slices.Contains(source.allowedHosts(), target.Hostname()) || title == "" {
			return
		}
		id := itemID(link, "")
		if seen[id] {
			return
		}
		seen[id] = true
		post := sourceItem{ID: id, Title: title, Document: model.Document{URL: link, Text: title}}
		if source.IndexURL != "" {
			post.PublishedAt = parseDate(item.Find("time[datetime]").First().AttrOr("datetime", ""))
		}
		items = append(items, post)
	})
	if len(items) == 0 {
		return nil, errors.New("forum list contains no readable topics")
	}
	return items, nil
}

/*
pageItems
@Description 先定位商品区，再按卡片拆分。只有整页代表一个活动时才留空 item_selector。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param data []byte 原始响应内容
@Param base *url.URL 页面最终地址，用于解析相对链接
@Param source Source 当前来源配置
@Return items []sourceItem 解析成功的候选条目
@Return err error 失败原因，成功为 nil
@Modify description 支持多级标题与 data-plan 标识，减少卡片重排影响。
*/
func pageItems(data []byte, base *url.URL, source Source) ([]sourceItem, error) {
	page, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	root := page.Find(firstText(source.ContentSelector, "main, article")).First()
	if root.Length() == 0 && source.ContentSelector == "" {
		root = page.Find("body")
	}
	if root.Length() == 0 {
		return nil, errors.New("configured page content not found")
	}
	parts := root
	if source.ItemSelector != "" {
		parts = root.Find(source.ItemSelector)
	}
	items := make([]sourceItem, 0, parts.Length())
	parts.Each(func(i int, part *goquery.Selection) {
		title := strings.TrimSpace(part.Find("h1, h2, h3, h4, h5, header").First().Text())
		document := makeDocument(base, title, part)
		if document.Text == "" && len(document.Images) == 0 {
			return
		}
		id := "page"
		if source.ItemSelector != "" {
			// BuyVM 等站点用 data-plan 而非 href 标识套餐。不能因卡片排序变化而串价。
			plan := part.Find("[data-plan]").AddBackFiltered("[data-plan]").First()
			id = firstText(part.AttrOr("id", ""), itemProductID(document.Links), plan.AttrOr("data-plan", ""), title, fmt.Sprintf("item-%d", i))
		}
		items = append(items, sourceItem{ID: id, Title: title, Document: document})
	})
	if len(items) == 0 {
		return nil, errors.New("page contains no readable products")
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
article
@Description 提取正文；LET 仅从首帖头部读取创建时间，避免回复顶帖造成误判。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param rawURL string 目标地址
@Param selector string 正文 CSS 选择器
@Param hosts []string 允许访问的域名集合
@Param title string 来源给出的标题
@Return doc model.Document 可引用的证据快照
@Return err error 失败原因，成功为 nil
*/
func (c collector) article(ctx context.Context, rawURL, selector string, hosts []string, title string) (model.Document, error) {
	data, base, err := c.fetch(ctx, rawURL, hosts)
	if err != nil {
		return model.Document{}, err
	}
	page, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return model.Document{}, err
	}
	selected := page.Find(firstText(selector, "main, article, #products")).First()
	if selected.Length() == 0 && selector == "" {
		selected = page.Find("body")
	}
	if selected.Length() == 0 {
		return model.Document{}, errors.New("article content not found")
	}
	document := makeDocument(base, title, selected)
	if base.Hostname() == "lowendtalk.com" || base.Hostname() == "www.lowendtalk.com" {
		// Vanilla's discussion header has the first post's creation time. Reply
		// and edit timestamps elsewhere on the page can be much more recent.
		created := page.Find(".ItemDiscussion").First().Find(".DateCreated time[datetime]").First()
		if posted := parseDate(created.AttrOr("datetime", "")); !posted.IsZero() {
			document.PublishedAt = &posted
		}
	}
	return document, nil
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
	selection = selection.Clone()
	selection.Find("script, style, noscript, svg, nav, footer, .visually-hidden").Remove()
	var text strings.Builder
	for _, node := range selection.Nodes {
		writeText(&text, node)
	}
	content := limitText(strings.TrimSpace(title+"\n"+text.String()), maxTextRunes)
	links := make([]string, 0)
	add := func(raw string) {
		link := resolveLink(base, raw)
		if link != "" && !slices.Contains(links, link) && len(links) < maxLinks {
			links = append(links, link)
		}
	}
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
itemID
@Description 优先按论坛主题编号去重，无主题号时回退到来源 ID 或规范链接。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param link string 待解析或核验的链接
@Param fallback string 无可用标识时的备选值
@Return id string 用于候选去重的条目标识
*/
func itemID(link, fallback string) string {
	parsed, err := url.Parse(link)
	if err == nil {
		if match := topicID.FindStringSubmatch(parsed.Path); len(match) > 1 {
			return match[1]
		}
	}
	return firstText(fallback, canonicalURL(link))
}

/*
itemProductID
@Description 在同一卡片的购买链接中查找商品 pid。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param links []string 证据中出现的链接
@Return pid string 首个商品 ID，未命中时为空
*/
func itemProductID(links []string) string {
	for _, link := range links {
		parsed, valid := publicURL(link)
		if valid && parsed.Query().Get("pid") != "" {
			return parsed.Query().Get("pid")
		}
	}
	return ""
}

/*
verificationPage
@Description 排除结算、账户和带操作参数的地址，仅供普通只读访问。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param link *url.URL 页面最终地址，用于解析相对链接
@Return allowed bool 是否允许普通只读抓取
*/
func verificationPage(link *url.URL) bool {
	path := strings.ToLower(link.Path)
	for _, part := range []string{"aff.php", "checkout", "cart.php", "logout", "unsubscribe", "payment", "/login", "/register", "/order/submit"} {
		if strings.Contains(path, part) {
			return false
		}
	}
	for k := range link.Query() {
		if slices.Contains([]string{"action", "a", "aff", "affiliate", "token", "session", "password"}, strings.ToLower(k)) {
			return false
		}
	}
	return true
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
	for index := range value {
		if size == 0 {
			return value[:index]
		}
		size--
	}
	return value
}
