package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"github.com/PuerkitoBio/goquery"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
)

var (
	privateSubject = regexp.MustCompile(`(?i)(reset password|password reset|invoice|login|verification code|order confirmation|payment received|your account|one.time|single.use|just for you|only for you|(?:unique|personal|private|individual|exclusive to you) (?:promo |coupon )?code|账单|登录|验证码|重置|订单|专属|一次性|仅限本人)`)
	privateLine    = regexp.MustCompile(`(?i)(unsubscribe|manage preferences|退订|收件人|account id|customer id|^dear |^hello |^hi |尊敬的|@)`)
	rawLink        = regexp.MustCompile(`https?://\S+`)
	personalPath   = regexp.MustCompile(`(?i)(?:track|pixel|redirect|unsubscribe|preferences|account|/click|/r/|/u/|/t/|/go/|/email/|[a-z0-9_-]{32,}|[0-9a-f]{8}-[0-9a-f]{4}-)`)
	mailParam      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,24}$`)
)

// mailbox 同一轮多来源共享的只读 IMAP 会话。
type mailbox struct {
	client  *imapclient.Client  // 访问服务的客户端
	prefix  string              // 邮箱、文件夹与 UIDVALIDITY 组成的游标前缀
	auth    string              // 受信任的收件认证服务器标识
	stop    func() bool         // 停止监听会话取消信号
	headers map[imap.UID][]byte // 按 UID 缓存已读信头
}

/*
close
@Description 注销取消回调并释放本轮共享的 IMAP 连接。
@Create ShirakawaTyu 2026-12-12 15:44:19
*/
func (b *mailbox) close() {
	// 正常退出先撤销上下文回调，避免随后取消整轮任务时再次关闭连接。
	if b.client != nil {
		b.stop()
		b.client.Close()
	}
}

/*
open
@Description 用 TLS 登录订阅邮箱，选择只读文件夹并构造可检测 UID 失效的游标前缀。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Return err error 失败原因，成功为 nil
*/
func (b *mailbox) open(ctx context.Context) error {
	addr, user, pass := os.Getenv("DEALS_IMAP_ADDR"), os.Getenv("DEALS_IMAP_USER"), os.Getenv("DEALS_IMAP_PASSWORD")
	folder := firstText(os.Getenv("DEALS_IMAP_FOLDER"), "INBOX")
	auth := strings.ToLower(os.Getenv("DEALS_IMAP_AUTHSERV"))
	if user == "" || pass == "" || auth == "" || addr == "" {
		return errors.New("missing IMAP settings")
	}
	// 只通过 TLS 登录；错误对外返回固定分类，不带账号、服务器响应或认证材料。
	c, err := imapclient.DialTLS(addr, &imapclient.Options{Dialer: &net.Dialer{Timeout: 10 * time.Second}})
	if err != nil {
		return errors.New("IMAP connection failed")
	}
	// IMAP 的 Wait 调用不接收 context，超时或热导入时通过关闭连接解除阻塞。
	b.client = c
	b.stop = context.AfterFunc(ctx, func() { c.Close() })
	if c.Login(user, pass).Wait() != nil {
		return errors.New("IMAP login failed")
	}
	box, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return errors.New("IMAP folder unavailable")
	}
	// UID 只在同一邮箱、文件夹及 UIDVALIDITY 内有意义，任一变化都按新邮箱回看。
	b.prefix = fmt.Sprintf("%s:%d:", hashText(addr, user, folder), box.UIDValidity)
	b.headers = make(map[imap.UID][]byte)
	b.auth = auth
	return nil
}

/*
read
@Description 先用信头鉴别来源，再用 BODY.PEEK 读取匹配的正文。整批成功才推进该来源的 UID 游标。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param s Source 当前来源配置
@Param m Merchant 已登记商家
@Param cursor string 上次成功轮询的游标
@Param now time.Time 本轮处理时间
@Return items []sourceItem 解析成功的候选条目
@Return value string 处理后的文本
@Return err error 失败原因，成功为 nil
*/
func (b *mailbox) read(ctx context.Context, s Source, m Merchant, cursor string, now time.Time) ([]sourceItem, string, error) {
	// 仅到期的邮件来源触发首次连接。登录或选箱失败后不在同一轮反复尝试。
	if b.client == nil {
		if err := b.open(ctx); err != nil {
			return nil, cursor, err
		}
	}
	if b.prefix == "" {
		return nil, cursor, errors.New("mailbox unavailable")
	}
	c, prefix := b.client, b.prefix
	var last imap.UID
	if strings.HasPrefix(cursor, prefix) {
		fmt.Sscan(strings.TrimPrefix(cursor, prefix), &last)
	}
	// 新邮箱只回看最近七天；已有有效游标时按 UID 增量读取，与邮件已读状态无关。
	criteria := &imap.SearchCriteria{Smaller: 8 << 20}
	if last == 0 {
		criteria.Since = now.Add(-7 * 24 * time.Hour)
	} else {
		var ids imap.UIDSet
		ids.AddRange(last+1, 0)
		criteria.UID = []imap.UIDSet{ids}
	}
	found, err := c.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, cursor, errors.New("IMAP search failed")
	}
	// 从小到大分批推进，保留超过本轮上限的邮件给下次处理。
	ids := found.AllUIDs()
	slices.Sort(ids)
	var items []sourceItem
	for _, id := range ids[:min(80, len(ids))] {
		if id <= last {
			continue
		}
		fetch := func(section *imap.FetchItemBodySection) ([]byte, error) {
			rows, err := c.Fetch(imap.UIDSetNum(id), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
			if err != nil || len(rows) != 1 {
				return nil, errors.New("IMAP fetch failed")
			}
			return rows[0].FindBodySection(section), nil
		}
		// 各商家共用同一轮信头缓存，但分别检查自己的发件人白名单。Peek 不改变已读标记。
		header, ok := b.headers[id]
		if !ok {
			header, err = fetch(&imap.FetchItemBodySection{Peek: true, Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"From", "Authentication-Results", "Subject"}})
			if err != nil {
				return nil, cursor, err
			}
			b.headers[id] = header
		}
		if allowedMessage(header, s, b.auth) {
			// 信头通过后才下载完整 MIME。网络错误返回旧游标，不能跨过未读到的内容。
			raw, err := fetch(&imap.FetchItemBodySection{Peek: true})
			if err != nil {
				return nil, cursor, err
			}
			if doc, ok := ParsePromotionMail(raw, s, m, b.auth); ok {
				items = append(items, sourceItem{ID: doc.URL, Document: doc, PublishedAt: *doc.PublishedAt})
			}
		}
		// 明确不属于该来源或不适合公开的邮件也算已检查，否则下一轮会一直重复扫描。
		last = id
	}
	return items, fmt.Sprintf("%s%d", prefix, last), nil
}

/*
allowedMessage
@Description 精确核对发件地址，并只接受受信收件服务器提供的认证结果。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param data []byte 原始邮件信头
@Param s Source 当前来源配置
@Param auth string 受信任的认证服务器标识
@Return trusted bool 发件人和认证结果是否匹配
*/
func allowedMessage(data []byte, s Source, auth string) bool {
	r, err := mail.CreateReader(bytes.NewReader(data))
	if err != nil {
		return false
	}
	defer r.Close()
	// 只接受唯一、完整匹配的发件地址。展示名称和相似域名都不能证明商家身份。
	from, err := r.Header.AddressList("From")
	if err != nil || len(from) != 1 {
		return false
	}
	sender := strings.ToLower(from[0].Address)
	_, domain, ok := strings.Cut(sender, "@")
	if !ok || !slices.Contains(s.Senders, sender) {
		return false
	}
	subject, _ := r.Header.Subject()
	if privateSubject.MatchString(subject) {
		return false
	}
	// 只信任收件服务写入的首个认证头，并要求同一项 DMARC 通过且 header.from 与发件域一致。
	server, checks, ok := strings.Cut(strings.ToLower(r.Header.Get("Authentication-Results")), ";")
	if !ok || strings.TrimSpace(server) != auth {
		return false
	}
	for _, check := range strings.Split(checks, ";") {
		fields := strings.Fields(check)
		if len(fields) > 0 && fields[0] == "dmarc=pass" && slices.Contains(fields, "header.from="+domain) {
			return true
		}
	}
	return false
}

/*
ParsePromotionMail
@Description 校验邮件来源、过滤私人内容并返回可供提取的脱敏证据。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param data []byte 原始邮件内容
@Param s Source 当前来源配置
@Param m Merchant 已登记商家
@Param auth string 受信任的认证服务器标识
@Return doc model.Document 可引用的证据快照
@Return accepted bool 邮件能否进入优惠提取
*/
func ParsePromotionMail(data []byte, s Source, m Merchant, auth string) (model.Document, bool) {
	// 此入口也可直接解析离线邮件，不能假定调用者已完成 IMAP 信头预检。
	if len(m.Hosts) == 0 || auth == "" || !allowedMessage(data, s, auth) {
		return model.Document{}, false
	}
	item, ok := mailItem(data, m)
	if ok {
		item.Document.PublishedAt = &item.PublishedAt
	}
	return item.Document, ok
}

/*
mailItem
@Description 解析 MIME 正文和图片，按邮件身份生成候选并排除专属优惠。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param data []byte 原始 MIME 内容
@Param m Merchant 已登记商家
@Return item sourceItem 脱敏后的邮件条目
@Return accepted bool 是否得到可采集的邮件条目
*/
func mailItem(data []byte, m Merchant) (sourceItem, bool) {
	r, err := mail.CreateReader(bytes.NewReader(data))
	if err != nil {
		return sourceItem{}, false
	}
	defer r.Close()
	subject, _ := r.Header.Subject()
	sent, _ := r.Header.Date()
	if sent.IsZero() || privateLine.MatchString(subject) || rawLink.MatchString(subject) {
		return sourceItem{}, false
	}
	// 邮件没有可公开访问的页面地址，HTML 相对路径以登记官网为基准解析。
	base, _ := url.Parse("https://" + m.Hosts[0] + "/")
	doc := model.Document{}
	var plain string
	var images []string
	// 分段限制解码后的大小，正文和图片分别处理，其他附件不进入模型输入。
	for {
		part, err := r.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return sourceItem{}, false
		}
		body, err := io.ReadAll(io.LimitReader(part.Body, maxSourceBytes+1))
		if err != nil || len(body) > maxSourceBytes {
			continue
		}
		typ := strings.ToLower(part.Header.Get("Content-Type"))
		switch {
		case strings.HasPrefix(typ, "text/html"):
			page, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
			if err == nil {
				doc = makeDocument(base, "", page.Find("body"))
			}
		case strings.HasPrefix(typ, "text/plain") || typ == "":
			plain = string(body)
		case strings.HasPrefix(typ, "image/") && len(images) < 3:
			if img := imageData(body); img != "" {
				images = append(images, img)
			}
		}
	}
	// HTML 优先，纯文本兜底。任一正文版本出现私人券或账户信息提示就拒绝整封邮件。
	text := firstText(doc.Text, plain)
	if privateSubject.MatchString(text) || privateSubject.MatchString(plain) {
		return sourceItem{}, false
	}
	// 先去掉称呼、退订和原始 URL，链接经下方独立清洗后再作为结构化字段返回。
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if !privateLine.MatchString(strings.TrimSpace(line)) {
			lines = append(lines, rawLink.ReplaceAllString(line, ""))
		}
	}
	doc.Text = limitText(subject+"\n"+strings.Join(lines, "\n"), maxTextRunes)
	doc.Labels = nil
	// 只保留商家站内的商品链接，去掉跟踪路径、个人标识和非必要查询参数。
	var links []string
	for _, raw := range append(doc.Links, textLink.FindAllString(text, 20)...) {
		u, ok := publicURL(raw)
		if !ok || !slices.Contains(m.Hosts, u.Hostname()) || privateLine.MatchString(u.Path) || personalPath.MatchString(u.Path) || len(u.Path) > 160 {
			continue
		}
		q := u.Query()
		for k := range q {
			if !m.publicParam(k) || len(q[k]) != 1 || !mailParam.MatchString(q.Get(k)) {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
		u.Fragment = ""
		if !slices.Contains(links, u.String()) && len(links) < maxLinks {
			links = append(links, u.String())
		}
	}
	// 远端图片还可能是跟踪像素；仅补充无参数、无私人路径的商家图片。
	for _, raw := range doc.Images {
		if u, ok := publicURL(raw); ok && slices.Contains(m.Hosts, u.Hostname()) && u.RawQuery == "" && u.Fragment == "" && len(images) < 3 && !personalPath.MatchString(u.Path) && !privateLine.MatchString(u.Path) {
			images = append(images, raw)
		}
	}
	doc.Links = links
	doc.Images = images
	// 证据用不可回访的 email: 哈希定位，不公开 Message-ID。缺失时用脱敏后的内容去重。
	id, _ := r.Header.MessageID()
	key := hashText(m.ID, firstText(id, hashDocument(doc, "")))
	doc.URL = "email:" + key
	return sourceItem{ID: key, Document: doc, Title: subject, PublishedAt: sent.UTC()}, true
}
