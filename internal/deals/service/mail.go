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

// One read-only session per polling pass, irrespective of merchant count.
type mailbox struct {
	client  *imapclient.Client
	prefix  string
	auth    string
	stop    func() bool
	headers map[imap.UID][]byte
}

func (b *mailbox) close() {
	if b.client != nil {
		b.stop()
		b.client.Close()
	}
}

func (b *mailbox) open(ctx context.Context) error {
	addr, user, pass := os.Getenv("DEALS_IMAP_ADDR"), os.Getenv("DEALS_IMAP_USER"), os.Getenv("DEALS_IMAP_PASSWORD")
	folder := firstText(os.Getenv("DEALS_IMAP_FOLDER"), "INBOX")
	auth := strings.ToLower(os.Getenv("DEALS_IMAP_AUTHSERV"))
	if user == "" || pass == "" || auth == "" || addr == "" {
		return errors.New("missing IMAP settings")
	}
	c, err := imapclient.DialTLS(addr, &imapclient.Options{Dialer: &net.Dialer{Timeout: 10 * time.Second}})
	if err != nil {
		return errors.New("IMAP connection failed")
	}
	b.client = c
	b.stop = context.AfterFunc(ctx, func() { c.Close() })
	if c.Login(user, pass).Wait() != nil {
		return errors.New("IMAP login failed")
	}
	box, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return errors.New("IMAP folder unavailable")
	}
	b.prefix = fmt.Sprintf("%s:%d:", hashText(addr, user, folder), box.UIDValidity)
	b.headers = make(map[imap.UID][]byte)
	b.auth = auth
	return nil
}

func (b *mailbox) read(ctx context.Context, s Source, m Merchant, cursor string, now time.Time) ([]sourceItem, string, error) {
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
		header, ok := b.headers[id]
		if !ok {
			header, err = fetch(&imap.FetchItemBodySection{Peek: true, Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"From", "Authentication-Results", "Subject"}})
			if err != nil {
				return nil, cursor, err
			}
			b.headers[id] = header
		}
		if allowedMessage(header, s, b.auth) {
			raw, err := fetch(&imap.FetchItemBodySection{Peek: true})
			if err != nil {
				return nil, cursor, err
			}
			if doc, ok := ParsePromotionMail(raw, s, m, b.auth); ok {
				items = append(items, sourceItem{ID: doc.URL, Document: doc, PublishedAt: *doc.PublishedAt})
			}
		}
		last = id
	}
	return items, fmt.Sprintf("%s%d", prefix, last), nil
}

func allowedMessage(data []byte, s Source, auth string) bool {
	r, err := mail.CreateReader(bytes.NewReader(data))
	if err != nil {
		return false
	}
	defer r.Close()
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
	// Only trust the receiving provider's first Authentication-Results field.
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

// ParsePromotionMail is shared by IMAP ingestion and local offline replay.
func ParsePromotionMail(data []byte, s Source, m Merchant, auth string) (model.Document, bool) {
	if len(m.Hosts) == 0 || auth == "" || !allowedMessage(data, s, auth) {
		return model.Document{}, false
	}
	item, ok := mailItem(data, m)
	if ok {
		item.Document.PublishedAt = &item.PublishedAt
	}
	return item.Document, ok
}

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
	base, _ := url.Parse("https://" + m.Hosts[0] + "/")
	doc := model.Document{}
	var plain string
	var images []string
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
	text := firstText(doc.Text, plain)
	if privateSubject.MatchString(text) || privateSubject.MatchString(plain) {
		return sourceItem{}, false
	}
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if !privateLine.MatchString(strings.TrimSpace(line)) {
			lines = append(lines, rawLink.ReplaceAllString(line, ""))
		}
	}
	doc.Text = limitText(subject+"\n"+strings.Join(lines, "\n"), maxTextRunes)
	doc.Labels = nil
	var links []string
	for _, raw := range append(doc.Links, textLink.FindAllString(text, 20)...) {
		u, ok := publicURL(raw)
		if !ok || !slices.Contains(m.Hosts, u.Hostname()) || privateLine.MatchString(u.Path) || personalPath.MatchString(u.Path) || len(u.Path) > 160 {
			continue
		}
		q := u.Query()
		for k := range q {
			if !slices.Contains([]string{"pid", "gid", "billingcycle", "region", "currency"}, k) || len(q[k]) != 1 || !mailParam.MatchString(q.Get(k)) {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
		u.Fragment = ""
		if !slices.Contains(links, u.String()) && len(links) < maxLinks {
			links = append(links, u.String())
		}
	}
	for _, raw := range doc.Images {
		if u, ok := publicURL(raw); ok && slices.Contains(m.Hosts, u.Hostname()) && u.RawQuery == "" && u.Fragment == "" && len(images) < 3 && !personalPath.MatchString(u.Path) && !privateLine.MatchString(u.Path) {
			images = append(images, raw)
		}
	}
	doc.Links = links
	doc.Images = images
	id, _ := r.Header.MessageID()
	key := hashText(m.ID, firstText(id, hashDocument(doc, "")))
	doc.URL = "email:" + key
	return sourceItem{ID: key, Document: doc, Title: subject, PublishedAt: sent.UTC()}, true
}
