package service

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

var endedText = regexp.MustCompile(`(?i)(expired|no longer valid|(?:sale|promotion|campaign|offer) (?:has )?ended|(?:promo|coupon) code is invalid|已过期|已停用|已失效|活动已结束)`)
var availableText = regexp.MustCompile(`(?i)(\bin stock\b|\bavailable\b|order now|buy now|add to cart|有货|现货|补货|立即购买)`)
var loginRequired = regexp.MustCompile(`(?i)(sign in to|login required|must (?:login|log in)|not eligible|minimum (?:order|spend)|请先登录|登录后使用|不符合条件)`)
var couponApplied = regexp.MustCompile(`(?i)(applied|redeemed|accepted|折扣已生效|已使用|已应用)`)

func (p *Pipeline) Recheck(ctx context.Context, now time.Time) error {
	if !p.recheckMu.TryLock() {
		return nil
	}
	defer p.recheckMu.Unlock()
	now = now.UTC()
	rows, err := p.store.Due(ctx, now)
	if err != nil {
		return err
	}
	cache := map[string]model.Document{}
	for _, c := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := p.review(ctx, c, now, cache)
		if errors.Is(err, errBudget) {
			return err
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			result = store.Review{Verdict: "unknown", Reason: "核验服务暂不可用"}
		}
		if e := p.store.Reviewed(ctx, c, result, now); e != nil {
			return e
		}
		if errors.Is(err, errModelUnavailable) {
			return err
		}
	}
	return nil
}

type reviewOption struct {
	ID uint `json:"id"`
	model.OfferTerms
	Stock string `json:"stock"`
}

func (p *Pipeline) review(ctx context.Context, c model.Campaign, now time.Time, cache map[string]model.Document) (store.Review, error) {
	unknown := store.Review{Verdict: "unknown", Reason: "缺少当前活动的有效证据"}
	rows, err := p.store.Options(ctx, []uint{c.ID})
	if err != nil {
		return unknown, err
	}
	var ids []uint
	var opts []reviewOption
	for _, o := range rows {
		ids = append(ids, o.ID)
		opts = append(opts, reviewOption{o.ID, o.Terms, o.Availability})
	}
	ev, err := p.store.ListEvidence(ctx, ids)
	if err != nil {
		return unknown, err
	}
	vendor, err := p.store.Vendor(ctx, c.MerchantID)
	if err != nil {
		return unknown, err
	}
	hosts := p.merchantByID[c.MerchantID].Hosts
	if len(hosts) == 0 && vendor.Host != "" {
		hosts = []string{vendor.Host}
	}
	var docs []model.Document
	var src Source
	var cartURL string
	var cartOption uint
	add := func(raw, view string) {
		u, ok := publicURL(raw)
		if strings.HasPrefix(view, "image:") {
			view = ""
		}
		if !ok || len(docs) >= 4 || !slices.Contains(hosts, u.Hostname()) || !verificationPage(u) || slices.ContainsFunc(docs, func(d model.Document) bool { return d.URL == raw && d.View == view }) {
			return
		}
		cacheKey := canonicalURL(raw) + "#" + view + "#" + src.ContentSelector
		d, hit := cache[cacheKey]
		if !hit {
			selector := ""
			if src.Kind == "page" && src.URL == raw {
				selector = src.ContentSelector
			}
			if view != "" {
				d, err = p.render(ctx, src, raw, view, "")
			} else {
				d, err = p.collector.article(ctx, raw, selector, hosts, "")
			}
			if err != nil {
				return
			}
			d.Official = true
			p.images(ctx, src, &d)
			cache[cacheKey] = d
		}
		docs = append(docs, d)
	}
	enabled := false
	for _, e := range ev {
		if e.SourceID != "" {
			progress, err := p.store.GetSourceProgress(ctx, e.SourceID)
			if err != nil {
				return unknown, err
			}
			if progress.Disabled {
				continue
			}
		}
		enabled = true
		if src.ID == "" || e.Kind == "website" {
			src = p.sourceByID[e.SourceID]
		}
		if e.Kind == "website" || e.Kind == "manual" {
			add(e.URL, e.View)
			for _, parent := range e.Path {
				add(parent, "")
			}
		}
	}
	if !enabled {
		return unknown, nil
	}
	if !src.Browser {
		for _, s := range p.settings.Sources {
			if s.Merchant == c.MerchantID && s.Browser {
				src.Browser = true
				break
			}
		}
	}
	for _, o := range rows {
		add(o.Terms.PurchaseURL, "")
		if cartOption == 0 && o.Terms.Coupon != "" && strings.Contains(o.Terms.PurchaseURL, "/cart.php?") && src.Browser && os.Getenv("DEALS_BROWSER_URL") != "" {
			cartOption = o.ID
			if doc, e := p.tryCoupon(ctx, src, o.Terms); e == nil {
				cartURL = doc.URL
				docs = append(docs, doc)
			}
		}
	}
	if len(docs) == 0 {
		return unknown, nil
	}
	var r store.Review
	input := map[string]any{"as_of": now, "id": c.ID, "campaign": c.Title, "merchant": c.Merchant, "first_seen": c.FirstSeen, "options": opts, "documents": docs}
	if err := p.ask(ctx, src.ID, "review", input, &r); err != nil {
		return unknown, err
	}
	i := slices.IndexFunc(docs, func(d model.Document) bool {
		return d.URL == r.URL && (quoted(d.Text, r.Quote) || (r.Image > 0 && r.Image <= len(d.Images) && r.Quote != ""))
	})
	if i < 0 || loginRequired.MatchString(r.Quote) {
		return unknown, nil
	}
	text := docs[i].Text
	if r.Image > 0 {
		text = r.Quote
	}
	r.Method = "website"
	if r.URL == cartURL {
		r.Method = "cart"
		if loginRequired.MatchString(text) || (r.Verdict == "valid" && !couponApplied.MatchString(r.Quote)) {
			return unknown, nil
		}
		if r.Verdict == "invalid" && !strings.Contains(labelKey(r.Quote), labelKey(rows[0].Terms.Coupon)) {
			return unknown, nil
		}
	} else if len(rows) > 0 && rows[0].Terms.Coupon != "" {
		if !strings.Contains(labelKey(r.Quote), labelKey(rows[0].Terms.Coupon)) {
			return unknown, nil
		}
	} else if !strings.Contains(labelKey(text), labelKey(c.Title)) {
		return unknown, nil
	}
	switch r.Verdict {
	case "invalid":
		if !endedText.MatchString(r.Quote) || (r.Method != "cart" && len(rows) > 0 && rows[0].Terms.Coupon == "" && !strings.Contains(labelKey(r.Quote), labelKey(c.Title))) {
			return unknown, nil
		}
	case "sold_out":
		if !soldOutText.MatchString(r.Quote) || r.Method == "cart" {
			return unknown, nil
		}
	case "valid":
	default:
		return unknown, nil
	}
	var valid []store.OptionReview
	for _, o := range r.Options {
		if r.Method == "cart" && o.ID != cartOption {
			continue
		}
		idx := slices.Index(ids, o.ID)
		if idx < 0 || !quoted(text, o.Quote) || slices.ContainsFunc(valid, func(v store.OptionReview) bool { return v.ID == o.ID }) {
			continue
		}
		t := rows[idx].Terms
		if len(rows) > 1 && (!strings.Contains(labelKey(o.Quote), labelKey(t.Plan)) || (t.Region != "" && !strings.Contains(labelKey(o.Quote), labelKey(t.Region)))) {
			continue
		}
		if r.Verdict == "sold_out" && o.Availability != "sold_out" {
			continue
		}
		if o.Availability == "sold_out" && !soldOutText.MatchString(o.Quote) {
			continue
		}
		if o.Availability == "available" && (!availableText.MatchString(o.Quote) || soldOutText.MatchString(o.Quote)) {
			continue
		}
		if !comparablePrice(t, o.Quote, o.Price) {
			o.Price = ""
		}
		valid = append(valid, o)
	}
	r.Options = valid
	if r.Verdict == "sold_out" && len(rows) > 1 && len(valid) != len(rows) {
		return unknown, nil
	}
	if c.State == model.Stock && r.Verdict == "valid" && !slices.ContainsFunc(valid, func(v store.OptionReview) bool { return v.Availability == "available" }) {
		return unknown, nil
	}
	r.Reason = limitText(r.Reason+" · "+r.Quote, 600)
	return r, nil
}

func (p *Pipeline) tryCoupon(ctx context.Context, s Source, t model.OfferTerms) (model.Document, error) {
	u, ok := publicURL(t.PurchaseURL)
	if !ok {
		return model.Document{}, errors.New("invalid product URL")
	}
	q := u.Query()
	if t.BillingMonths != nil {
		cycle := map[int]string{1: "monthly", 3: "quarterly", 6: "semiannually", 12: "annually", 24: "biennially", 36: "triennially"}[*t.BillingMonths]
		if cycle == "" || (q.Get("billingcycle") != "" && !strings.EqualFold(q.Get("billingcycle"), cycle)) {
			return model.Document{}, errors.New("unknown or conflicting billing cycle")
		}
		q.Set("billingcycle", cycle)
	}
	u.RawQuery = q.Encode()
	doc, err := p.render(ctx, s, u.String(), "cart", t.Coupon)
	if err == nil && t.Region != "" && !strings.Contains(labelKey(doc.BeforeCoupon+" "+doc.Text), labelKey(t.Region)) {
		return model.Document{}, errors.New("unconfirmed cart region")
	}
	return doc, err
}

// A bare number on a product page can be the RAM size or a monthly equivalent.
func comparablePrice(t model.OfferTerms, quote, price string) bool {
	if !containsPrice(quote, price) || t.BillingMonths == nil || t.Currency == "" {
		return false
	}
	q := labelKey(quote)
	if t.Coupon != "" && !strings.Contains(q, labelKey(t.Coupon)) {
		return false
	}
	if !strings.Contains(q, labelKey(t.Currency)) && !(t.Currency == "USD" && strings.Contains(q, "$")) {
		return false
	}
	months := *t.BillingMonths
	if months == 12 && (strings.Contains(q, "/year") || strings.Contains(q, "annually") && !strings.Contains(q, "semiannually") || strings.Contains(q, "年付")) {
		return true
	}
	if months == 1 && (strings.Contains(q, "/mo") || strings.Contains(q, "monthly") || strings.Contains(q, "月付")) {
		return true
	}
	return months > 0 && strings.Contains(q, strconv.Itoa(months)+"month")
}
func quoted(text, quote string) bool {
	q := strings.Join(strings.Fields(quote), " ")
	return q != "" && strings.Contains(strings.Join(strings.Fields(text), " "), q)
}

func (p *Pipeline) render(ctx context.Context, s Source, raw, view, coupon string) (model.Document, error) {
	var d model.Document
	u, ok := publicURL(raw)
	if !ok || !s.Browser || os.Getenv("DEALS_BROWSER_URL") == "" {
		return d, errors.New("browser disabled")
	}
	m := p.merchantHost[u.Hostname()]
	if m.ID == "" || s.Merchant != "" && m.ID != s.Merchant {
		return d, errors.New("not a registered merchant")
	}
	if view == "cart" {
		if coupon == "" || !strings.HasSuffix(u.Path, "/cart.php") || u.Query().Get("pid") == "" || len(u.Query()["pid"]) != 1 || strings.Trim(u.Query().Get("pid"), "0123456789") != "" {
			return d, errors.New("not a coupon product")
		}
		q := u.Query()
		for key := range q {
			if !slices.Contains([]string{"pid", "billingcycle", "region", "currency", "location"}, key) {
				q.Del(key)
			}
		}
		q.Set("a", "add")
		u.RawQuery = q.Encode()
	} else if !verificationPage(u) {
		return d, errors.New("not a public view")
	}
	browser := newExtractor(os.Getenv("DEALS_BROWSER_URL"), p.extractor.token)
	_, err := browser.call(ctx, "render", map[string]any{"url": u.String(), "hosts": m.Hosts, "selector": s.Views[view], "coupon": coupon}, &d)
	if err != nil {
		return d, err
	}
	d.Official = true
	d.View = view
	if view == "cart" {
		d.URL = raw + "#cart"
	}
	return d, nil
}
