package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	_ "golang.org/x/image/webp"
)

var discountText = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?\s*(?:%|折)|优惠码|coupon|promo code|black friday|特价|补货)`)

/*
ask
@Description 检查每日预算，并按来源和动作记录调用次数、失败与用量。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param source string 用量归属的来源 ID
@Param action string 调用的操作名称
@Param input any 请求载荷
@Param output any 用于接收解码结果的指针
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) ask(ctx context.Context, source, action string, input, output any) error {
	budget, _ := strconv.Atoi(os.Getenv("DEALS_DAILY_TOKENS"))
	if budget > 0 && p.store.OverBudget(ctx, budget) {
		return errBudget
	}
	tokens, err := p.extractor.call(ctx, action, input, output)
	if usageErr := p.store.Usage(ctx, source, action, tokens, err != nil); usageErr != nil && err == nil {
		return usageErr
	}
	return err
}

var errBudget = errors.New("daily deals token budget exhausted")

/*
screen
@Description 只批量初筛同源纯文本。图片、续跑候选和模型漏答的条目仍进入逐条提取。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param rows []model.Candidate 本批待处理候选
@Param now time.Time 本轮处理时间
@Return skip map[string]bool 确认可跳过的候选键集合
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) screen(ctx context.Context, rows []model.Candidate, now time.Time) (map[string]bool, error) {
	groups := map[string][]model.Candidate{}
	for _, c := range rows {
		s := p.sourceByID[c.SourceID]
		if (s.Forum != "" || s.Kind == "telegram") && len(c.Document.Images) == 0 && len(c.Resume) == 0 {
			groups[c.SourceID] = append(groups[c.SourceID], c)
		}
	}
	skip := map[string]bool{}
	for id, items := range groups {
		if len(items) < 3 {
			continue
		}
		summaries := map[string]string{}
		for i, c := range items {
			summaries[strconv.Itoa(i)] = limitText(c.Title+" "+c.Document.Text, 480)
			if !c.PublishedAt.IsZero() {
				summaries[strconv.Itoa(i)] = c.PublishedAt.UTC().Format(time.RFC3339) + " " + summaries[strconv.Itoa(i)]
			}
		}
		// 使用批次内序号关联判断，未明确要求跳过的条目交给后续提取。
		var out struct {
			Decisions map[string]string `json:"decisions"` // 序号到初筛结论的映射
		}
		if err := p.ask(ctx, id, "screen", map[string]any{"items": summaries, "as_of": now}, &out); err != nil {
			if errors.Is(err, errModelUnavailable) || errors.Is(err, errBudget) {
				return nil, err
			}
			continue // fail open to individual extraction
		}
		for i, c := range items {
			if out.Decisions[strconv.Itoa(i)] == "skip" {
				skip[c.Key] = true
			}
		}
	}
	return skip, nil
}

/*
images
@Description 将允许域名下的图片转为内联快照，避免模型服务自行访问外部地址。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param s Source 当前来源配置
@Param d *model.Document 待原地更新图片的文档
*/
func (p *Pipeline) images(ctx context.Context, s Source, d *model.Document) {
	var data []string
	hosts := append(s.allowedHosts(), s.Images...)
	hosts = append(hosts, p.merchantByID[s.Merchant].Hosts...)
	if u, ok := publicURL(d.URL); ok {
		hosts = append(hosts, u.Hostname())
	}
	for _, raw := range d.Images {
		if strings.HasPrefix(raw, "data:image/") {
			data = append(data, raw)
			continue
		}
		u, ok := publicURL(raw)
		if !ok {
			continue
		}
		if s.Kind == "telegram" && (strings.HasSuffix(u.Hostname(), ".telegram-cdn.org") || strings.HasSuffix(u.Hostname(), ".cdn-telegram.org") || strings.HasSuffix(u.Hostname(), ".telesco.pe")) {
			hosts = append(hosts, u.Hostname())
		}
		b, _, err := p.collector.fetch(ctx, raw, hosts)
		if err != nil {
			continue
		}
		if img := imageData(b); img != "" {
			data = append(data, img)
		}
	}
	d.Images = data
}

/*
imageData
@Description 校验图片格式、字节大小和像素上限后编码为 data URI。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param b []byte 图片原始字节
@Return image string 图片数据 URI，校验不通过时为空
*/
func imageData(b []byte) string {
	typ := http.DetectContentType(b)
	if len(b) > maxSourceBytes || !slices.Contains([]string{"image/png", "image/jpeg", "image/webp", "image/gif"}, typ) {
		return ""
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || size.Width < 32 || size.Height < 32 || size.Width > 8192 || size.Height > 8192 || size.Width*size.Height > 16000000 {
		return ""
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(b)
}

// progress 同一候选版本的多轮提取断点。
type progress struct {
	At        time.Time          // 记录时间
	Documents []model.Document   // 已采集的证据快照
	Rounds    [][]extractedOffer // 已完成轮次的模型结果
	Rendered  bool               // 是否已使用本次渲染机会
}

/*
explore
@Description 只跟进证据中出现且获准访问的链接。每轮保存上下文，失败后从同一候选版本续跑。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param s Source 当前来源配置
@Param c model.Candidate 当前候选及其内容版本
@Param req extractionRequest 本轮提取请求
@Return items []model.OfferWithEvidence 已通过证据检查的报价
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) explore(ctx context.Context, s Source, c model.Candidate, req extractionRequest) ([]model.OfferWithEvidence, error) {
	req.Workflow = s.Workflow
	if s.Browser && os.Getenv("DEALS_BROWSER_URL") != "" {
		req.Views = []string{"default"}
		for k := range s.Views {
			req.Views = append(req.Views, k)
		}
	}
	p.images(ctx, s, &req.Documents[0])
	if len(c.Document.Images) > 0 && len(req.Documents[0].Images) == 0 && (len(c.Document.Text) < 20 || s.Kind == "email") {
		return nil, errors.New("missing image evidence")
	}
	seen := map[string]bool{canonicalURL(c.Document.URL): true}
	limit := s.MaxFetch
	if limit == 0 {
		limit = 4
	}
	var saved progress
	if len(c.Resume) > 0 && json.Unmarshal(c.Resume, &saved) == nil && req.AsOf.Sub(saved.At) < time.Hour && len(saved.Documents) > 0 {
		req.Documents = saved.Documents
		limit -= len(req.Documents) - 1
		for _, doc := range req.Documents {
			seen[canonicalURL(doc.URL)] = true
		}
		if saved.Rendered {
			req.Views = nil
		}
	} else {
		saved = progress{At: req.AsOf}
	}
	var results []model.OfferWithEvidence
	merchants := map[string]Merchant{}
	disabled := map[string]bool{}
	for host, m := range p.merchantHost {
		merchants[host] = m
	}
	if s.Forum != "" {
		dynamic, err := p.store.Vendors(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range dynamic {
			if merchants[v.Host].ID == "" {
				merchants[v.Host] = Merchant{ID: v.ID, Name: v.Name, Hosts: []string{v.Host}}
			}
			if v.Disabled {
				disabled[v.ID] = true
			}
		}
	}
	// Outgoing evidence must corroborate the original campaign. Never use a
	// normal product price to certify a different coupon or payment term.
	var originals []model.OfferWithEvidence
	for round := 0; round < 4; round++ {
		if round >= len(saved.Rounds) && round > 0 {
			saved.Documents = req.Documents
			buf, err := json.Marshal(saved)
			if err != nil {
				return nil, err
			}
			if err = p.store.Checkpoint(ctx, c, buf); err != nil {
				return nil, err
			}
		}
		replay := round < len(saved.Rounds)
		req.VerificationLinks = []string{}
		parents := map[string]string{}
		if round < 3 && limit > 0 {
			for _, d := range req.Documents {
				for _, link := range d.Links {
					u, ok := publicURL(link)
					if !ok || !verificationPage(u) || seen[canonicalURL(link)] || len(req.VerificationLinks) >= 100 {
						continue
					}
					merchant := merchants[u.Hostname()]
					if merchant.ID == "" || disabled[merchant.ID] || (s.Merchant != "" && merchant.ID != s.Merchant) {
						continue
					}
					parents[link] = d.URL
					if !slices.Contains(req.VerificationLinks, link) {
						req.VerificationLinks = append(req.VerificationLinks, link)
					}
				}
			}
		}
		var out extraction
		if replay {
			out.Offers = saved.Rounds[round]
		} else if err := p.ask(ctx, s.ID, "extract", req, &out); err != nil {
			return nil, err
		}
		accepted := p.acceptOffers(s, c, req.Documents, out.Offers, req.AsOf, merchants)
		if round == 0 && !c.Document.Official {
			originals = accepted
		}
		for _, a := range accepted {
			if p.store.Disabled(ctx, a.Record.MerchantID) {
				continue
			}
			if a.Evidence.URL != c.Document.URL {
				parent := a.Evidence.URL
				for i := len(req.Documents) - 1; i >= 0; i-- {
					if req.Documents[i].URL != parent {
						continue
					}
					parent = req.Documents[i].Parent
					if canonicalURL(parent) != "" {
						a.Evidence.Path = append(a.Evidence.Path, parent)
					}
				}
				slices.Reverse(a.Evidence.Path)
				if len(originals) > 0 && !slices.ContainsFunc(originals, func(prev model.OfferWithEvidence) bool {
					return prev.CampaignKey == a.CampaignKey && prev.Record.Terms.Price == a.Record.Terms.Price && prev.Record.Terms.Currency == a.Record.Terms.Currency && prev.Record.PlanKey == a.Record.PlanKey
				}) {
					continue
				}
				if len(originals) == 0 {
					_, kind := p.identifyMerchant(s, c.Author, c.Document, a.Record.Merchant)
					if kind != "email" {
						a.Additional = append(a.Additional, model.SourceEvidence{Key: hashText(kind, canonicalURL(c.Document.URL), ""), SourceID: s.ID, Kind: kind, Name: s.Name, URL: c.Document.URL, SeenAt: c.CollectedAt, Author: c.Author, DocumentHash: hashDocument(c.Document, "")})
					}
				}
			}
			results = append(results, a)
		}
		if replay {
			continue
		}
		if round == 3 {
			break
		}
		before := len(req.Documents)
		saved.Rounds = append(saved.Rounds, out.Offers)
		if out.Render != "" && slices.Contains(req.Views, out.Render) {
			doc, err := p.render(ctx, s, req.Documents[before-1].URL, out.Render, "")
			if err != nil {
				return nil, err
			}
			req.Views = nil
			saved.Rendered = true
			doc.Parent = req.Documents[before-1].Parent
			p.images(ctx, s, &doc)
			req.Documents[before-1] = doc
			continue
		}
		for _, request := range out.VerifyLinks {
			link := observedLink(req.VerificationLinks, request)
			u, ok := publicURL(link)
			if !ok || limit == 0 || seen[canonicalURL(link)] {
				continue
			}
			seen[canonicalURL(link)] = true
			limit--
			doc, err := p.collector.article(ctx, link, "", merchants[u.Hostname()].Hosts, "")
			if err != nil {
				if len(results) == 0 {
					return nil, fmt.Errorf("follow up: %w", err)
				}
				continue
			}
			doc.Official = p.merchantHost[u.Hostname()].ID != ""
			doc.Parent = parents[link]
			p.images(ctx, s, &doc)
			req.Documents = append(req.Documents, doc)
		}
		if len(req.Documents) == before {
			break
		}
	}
	return results, nil
}
