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

type sourceItem struct {
	ID          string
	Title       string
	Author      string
	PublishedAt time.Time
	Document    model.Document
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

type collector struct{ client *http.Client }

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

func firstItemID(items []sourceItem, fallback string) string {
	if len(items) == 0 {
		return fallback
	}
	return items[0].ID
}

type feedLink struct {
	Text string `xml:",chardata"`
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

type feedEntry struct {
	ID          string     `xml:"id"`
	GUID        string     `xml:"guid"`
	Links       []feedLink `xml:"link"`
	Title       string     `xml:"title"`
	Description string     `xml:"description"`
	Summary     string     `xml:"summary"`
	Content     string     `xml:"content"`
	Encoded     string     `xml:"encoded"`
	Categories  []string   `xml:"category"`
	Creator     string     `xml:"creator"`
	Author      string     `xml:"author>name"`
	PubDate     string     `xml:"pubDate"`
	Published   string     `xml:"published"`
}

func feedItems(data []byte, base *url.URL, source Source) ([]sourceItem, error) {
	var feed struct {
		XMLName xml.Name
		Items   []feedEntry `xml:"channel>item"`
		Entries []feedEntry `xml:"entry"`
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
		title := strings.TrimSpace(part.Find("h1, h2, h3, header").First().Text())
		document := makeDocument(base, title, part)
		if document.Text == "" && len(document.Images) == 0 {
			return
		}
		id := "page"
		if source.ItemSelector != "" {
			id = firstText(part.AttrOr("id", ""), itemProductID(document.Links), title, fmt.Sprintf("item-%d", i))
		}
		items = append(items, sourceItem{ID: id, Title: title, Document: document})
	})
	if len(items) == 0 {
		return nil, errors.New("page contains no readable products")
	}
	return items, nil
}

func (c collector) telegram(ctx context.Context, source Source, data []byte, base *url.URL, cursor string) ([]sourceItem, string, error) {
	var items []sourceItem
	channel := strings.TrimPrefix(strings.TrimRight(base.Path, "/"), "/s/")
	newCursor := cursor
	for pageNumber := 0; pageNumber < 3; pageNumber++ {
		page, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
		if err != nil {
			return nil, cursor, err
		}
		messages := page.Find(".tgme_widget_message[data-post]")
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
			content := message.Find(".tgme_widget_message_text, .tgme_widget_message_photo_wrap")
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

func itemID(link, fallback string) string {
	parsed, err := url.Parse(link)
	if err == nil {
		if match := topicID.FindStringSubmatch(parsed.Path); len(match) > 1 {
			return match[1]
		}
	}
	return firstText(fallback, canonicalURL(link))
}

func itemProductID(links []string) string {
	for _, link := range links {
		parsed, valid := publicURL(link)
		if valid && parsed.Query().Get("pid") != "" {
			return parsed.Query().Get("pid")
		}
	}
	return ""
}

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

func parseDate(raw string) time.Time {
	for _, format := range []string{time.RFC3339, time.RFC1123Z, time.RFC1123, time.RFC822Z} {
		if parsed, err := time.Parse(format, strings.TrimSpace(raw)); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func firstText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func limitText(value string, size int) string {
	for index := range value {
		if size == 0 {
			return value[:index]
		}
		size--
	}
	return value
}
