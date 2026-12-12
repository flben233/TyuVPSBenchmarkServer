package service

import (
	"context"
	"errors"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
)

/*
Publish
@Description 按持久化的上新截止时间分批消费候选；失败保留重试，不把超时视为无优惠。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Return err error 失败原因，成功为 nil
@Modify description 导入时中止旧版提取任务。
@Modify description 先按来源组批投递 Agent，只在未切换或对照来源运行旧流程。
*/
func (p *Pipeline) Publish(ctx context.Context, now time.Time) error {
	if !p.publishMu.TryLock() {
		return nil
	}
	defer p.publishMu.Unlock()
	ctx, done := p.jobContext(ctx)
	defer done()
	cutoff, err := p.store.Cutoff(ctx, now, p.update)
	if err != nil {
		return err
	}
	pending, err := p.store.ListPendingCandidates(ctx, cutoff, now, 12)
	if err != nil {
		return err
	}
	var enabled []model.Candidate
	for _, c := range pending {
		state, err := p.store.GetSourceProgress(ctx, c.SourceID)
		if err != nil {
			return err
		}
		if state.Disabled || p.store.Disabled(ctx, p.sourceByID[c.SourceID].Merchant) {
			if err := p.store.ScheduleRetry(ctx, c, now.Add(p.update)); err != nil {
				return err
			}
			continue
		}
		enabled = append(enabled, c)
	}
	enabled, err = p.batchCandidates(ctx, enabled, now.UTC())
	if err != nil {
		return err
	}
	skip, err := p.screen(ctx, enabled, now)
	if err != nil {
		return err
	}
	for _, candidate := range enabled {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		source, configured := p.sourceByID[candidate.SourceID]
		if !configured || skip[candidate.Key] {
			if err := p.store.Publish(ctx, candidate, nil); err != nil {
				return err
			}
			continue
		}
		items, err := p.extractCandidate(ctx, source, candidate, now.UTC())
		if err == nil {
			if err := p.store.Publish(ctx, candidate, items); err != nil {
				return err
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errBudget) {
			return err
		}
		if err := p.store.ScheduleRetry(ctx, candidate, now.UTC().Add(15*time.Minute)); err != nil {
			return err
		}
		if errors.Is(err, errModelUnavailable) {
			return err
		}
		log.Printf("deals extract %s: %v", source.ID, err)
	}
	return nil
}

/*
extractCandidate
@Description 将候选快照、首发时间和当前核验时间组装为首轮提取请求。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param candidate model.Candidate 当前候选及其内容版本
@Param now time.Time 本轮处理时间
@Return items []model.OfferWithEvidence 已通过证据检查的报价
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) extractCandidate(ctx context.Context, source Source, candidate model.Candidate, now time.Time) ([]model.OfferWithEvidence, error) {
	document := candidate.Document
	if document.Links == nil {
		document.Links = []string{}
	}
	if !candidate.PublishedAt.IsZero() {
		published := candidate.PublishedAt.UTC()
		document.PublishedAt = &published
	}
	request := extractionRequest{
		AsOf:              now.UTC(),
		Documents:         []model.Document{document},
		MerchantHint:      p.merchantByID[source.Merchant].Name,
		VerificationLinks: make([]string, 0),
	}
	return p.explore(ctx, source, candidate, request)
}

/*
observedLink
@Description 将模型请求的链接映射回证据中实际观察到的地址。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param links []string 证据中出现的链接
@Param requested string 模型请求的目标地址
@Return url string 证据中的原始地址，未匹配则为空
*/
func observedLink(links []string, requested string) string {
	target := canonicalURL(requested)
	if target == "" {
		return ""
	}
	for _, link := range links {
		if canonicalURL(link) == target {
			return link
		}
	}
	return ""
}

var (
	moneyPattern = regexp.MustCompile(`[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?`)
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	soldOutText  = regexp.MustCompile(`(?i)(sold[\s-]+out|out of stock|\b0 in stock|售罄|缺货|库存[：: ]*0\b)`)
)

/*
acceptOffers
@Description 逐条核对证据、币种账期、库存和商家归属，过滤无法支持的模型输出。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param source Source 当前来源配置
@Param candidate model.Candidate 当前候选及其内容版本
@Param documents []model.Document 可供引用的文档
@Param offers []extractedOffer 模型提出的报价
@Param now time.Time 本轮处理时间
@Param merchants map[string]Merchant 按域名索引的商家
@Return items []model.OfferWithEvidence 已通过证据检查的报价
@Modify description 对已配置固定名称的官网专页统一跨来源活动名。
*/
func (p *Pipeline) acceptOffers(source Source, candidate model.Candidate, documents []model.Document, offers []extractedOffer, now time.Time, merchants map[string]Merchant) []model.OfferWithEvidence {
	results := make([]model.OfferWithEvidence, 0, len(offers))
	for _, draft := range offers {
		index := slices.IndexFunc(documents, func(doc model.Document) bool { return doc.URL == draft.EvidenceURL })
		if index < 0 || strings.TrimSpace(draft.Plan) == "" {
			continue
		}
		document := documents[index]
		quote := strings.Join(strings.Fields(draft.Quote), " ")
		text := strings.Join(strings.Fields(document.Text), " ")
		fromImage := draft.Image > 0 && draft.Image <= len(document.Images)
		evidence := text
		if fromImage {
			evidence = quote
		}
		if quote == "" || (!fromImage && !strings.Contains(text, quote)) ||
			(draft.Coupon != "" && !strings.Contains(evidence, draft.Coupon)) {
			continue
		}
		if draft.Price != "" && !containsPrice(quote, draft.Price) {
			if !model.IsInactive(draft.Availability) {
				continue
			}
			draft.Price = ""
		}
		if draft.RenewalPrice != "" && !containsPrice(text, draft.RenewalPrice) && !(fromImage && containsPrice(quote, draft.RenewalPrice)) {
			draft.RenewalPrice, draft.RenewalCurrency, draft.RenewalMonths = "", "", nil
		}
		merchant, kind := p.identifyMerchant(source, candidate.Author, document, draft.Merchant)
		// 转发文案经常把套餐名当作活动名。只有管理员明确标记的官网专页可统一名称，
		// 没有明示期次的专页使用原始年份，避免转发者把套餐名或“常年”当作期次。
		if kind == "website" {
			if name := p.campaignNames[canonicalURL(document.URL)]; name != "" {
				draft.Campaign = name
				if !strings.Contains(labelKey(evidence), labelKey(draft.Edition)) {
					draft.Edition = ""
				}
			}
		}
		if kind == "email" && (!draft.PublicPromotion || privateSubject.MatchString(quote) || privateLine.MatchString(quote)) {
			continue
		}
		general := draft.Price == "" && !model.IsInactive(draft.Availability) && (draft.Coupon != "" || discountText.MatchString(quote))
		if merchant.Name == "" || (draft.Price == "" && !general && !model.IsInactive(draft.Availability)) {
			continue
		}
		draft.PurchaseURL = findPurchaseURL(draft.PurchaseURL, document)
		if u, ok := publicURL(draft.PurchaseURL); ok && len(merchant.Hosts) > 0 && !slices.Contains(merchant.Hosts, u.Hostname()) {
			draft.PurchaseURL = ""
		}
		if draft.Availability == "sold_out" && !soldOutText.MatchString(quote) {
			continue
		}
		if draft.Availability == "expired" && !endedText.MatchString(quote) {
			at, err := time.Parse(time.RFC3339, draft.ExpiresAt)
			if err != nil || at.After(now) {
				continue
			}
		}
		completeTerms := draft.BillingMonths != nil && *draft.BillingMonths >= 0 &&
			*draft.BillingMonths <= 120 && currencyCode.MatchString(draft.Currency)
		if !completeTerms && !general && !model.IsInactive(draft.Availability) {
			continue
		}
		if !completeTerms {
			draft.BillingMonths = nil
		}
		host := ""
		if kind == "community" && p.merchantByID[merchant.ID].ID == "" {
			if u, ok := publicURL(observedLink(document.Links, draft.OfficialURL)); ok && !slices.Contains([]string{"t.me", "bit.ly", "t.co", "tinyurl.com", "github.com", "linktr.ee"}, u.Hostname()) && !slices.Contains(source.allowedHosts(), u.Hostname()) && verificationPage(u) && !strings.Contains(strings.ToLower(u.RawQuery), "aff") {
				host = u.Hostname()
				if known := merchants[host]; known.ID != "" {
					merchant = known
				} else {
					// Different domains can advertise under the same display name.
					merchant.ID = "auto:" + strings.TrimPrefix(host, "www.")
				}
				if target, valid := publicURL(draft.PurchaseURL); !valid || target.Hostname() != host {
					draft.PurchaseURL = u.String()
				}
			}
		}
		result := prepareOffer(merchant, kind, source, candidate, document, draft, quote, now)
		result.Host = host
		if fromImage {
			result.Evidence.View = "image:" + strconv.Itoa(draft.Image)
		}
		results = append(results, result)
	}
	return results
}

/*
containsPrice
@Description 匹配完整金额，避免把长数字的子串当作报价。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param text string 证据正文
@Param price string 待核验的金额
@Return found bool 引文是否包含该金额
*/
func containsPrice(text, price string) bool {
	value, err := strconv.ParseFloat(price, 64)
	if err != nil || value < 0 {
		return false
	}
	for _, match := range moneyPattern.FindAllString(text, -1) {
		if candidate, err := strconv.ParseFloat(strings.ReplaceAll(match, ",", ""), 64); err == nil && candidate == value {
			return true
		}
	}
	return false
}

/*
identifyMerchant
@Description 根据登记域名、商家别名和论坛账号区分官方及社区来源。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param source Source 当前来源配置
@Param author string 发布者账号
@Param document model.Document 当前证据快照
@Param modelName string 模型提供的商家名称
@Return merchant Merchant 匹配的商家
@Return kind string 来源分类
*/
func (p *Pipeline) identifyMerchant(source Source, author string, document model.Document, modelName string) (Merchant, string) {
	if document.Official {
		parsed, valid := publicURL(document.URL)
		if valid {
			if owner := p.merchantHost[parsed.Hostname()]; owner.ID != "" {
				return owner, "website"
			}
		}
	}
	if source.Kind == "telegram" || source.Kind == "email" {
		return p.merchantByID[source.Merchant], source.Kind
	}
	for _, merchant := range p.settings.Merchants {
		if author != "" && slices.ContainsFunc(merchant.ForumAccounts[source.Forum], func(account string) bool {
			return strings.EqualFold(strings.TrimSpace(account), strings.TrimSpace(author))
		}) {
			return merchant, "merchant_forum"
		}
	}
	for _, merchant := range p.settings.Merchants {
		if labelKey(merchant.Name) == labelKey(modelName) || labelKey(merchant.ID) == labelKey(modelName) ||
			slices.ContainsFunc(merchant.Aliases, func(alias string) bool { return labelKey(alias) == labelKey(modelName) }) {
			return merchant, "community"
		}
	}
	return Merchant{ID: labelKey(modelName), Name: strings.TrimSpace(modelName)}, "community"
}

/*
findPurchaseURL
@Description 只保留原文或已观察链接中出现的购买地址。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param raw string 原始地址
@Param document model.Document 当前证据快照
@Return url string 经证据确认的购买地址
*/
func findPurchaseURL(raw string, document model.Document) string {
	if link := observedLink(document.Links, raw); link != "" {
		if parsed, valid := publicURL(link); valid && parsed.Hostname() != "t.me" &&
			!strings.HasSuffix(parsed.Hostname(), "nodeseek.com") && parsed.Hostname() != "lowendtalk.com" {
			return link
		}
	}
	if document.Official && canonicalURL(raw) != "" && canonicalURL(raw) == canonicalURL(document.URL) {
		return document.URL
	}
	return ""
}

/*
prepareOffer
@Description 生成活动键、套餐键和来源引用，区分发布时间与核验时间。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param merchant Merchant 已识别的商家
@Param kind string 判定的来源类型
@Param source Source 当前来源配置
@Param candidate model.Candidate 当前候选及其内容版本
@Param document model.Document 当前证据快照
@Param draft extractedOffer 待转换的报价草稿
@Param quote string 引用的证据片段
@Param now time.Time 本轮处理时间
@Return item model.OfferWithEvidence 关联活动及来源的报价
*/
func prepareOffer(merchant Merchant, kind string, source Source, candidate model.Candidate, document model.Document, draft extractedOffer, quote string, now time.Time) model.OfferWithEvidence {
	rank := 1
	var verifiedAt *time.Time
	if kind == "website" {
		rank = 3
		if draft.Price != "" || draft.Coupon != "" || discountText.MatchString(quote) {
			verifiedAt = &now
		}
	} else if kind != "community" {
		rank = 2
	}
	var expiresAt *time.Time
	if parsed, err := time.Parse(time.RFC3339, draft.ExpiresAt); err == nil {
		expiresAt = &parsed
	}
	product := itemProductID([]string{draft.PurchaseURL})
	if product != "" {
		product = "pid:" + labelKey(product)
	} else if draft.SKU != "" {
		product = "sku:" + labelKey(draft.SKU)
	}
	title := firstText(draft.Campaign, draft.Plan)
	edition := draft.Edition
	if edition == "" {
		at := candidate.PublishedAt
		if at.IsZero() {
			at = now
		}
		edition = strconv.Itoa(at.Year())
	}
	campaignKey := hashText(merchant.ID, labelKey(title), labelKey(edition), labelKey(draft.Coupon))
	var key, planKey string
	if draft.BillingMonths != nil || !model.IsInactive(draft.Availability) || product == "" {
		eligibility := draft.Eligibility
		if eligibility == "all" {
			eligibility = ""
		}
		months := "none"
		if draft.BillingMonths != nil {
			months = strconv.Itoa(*draft.BillingMonths)
		}
		conditions := []string{campaignKey, labelKey(draft.Region), months,
			draft.Currency, labelKey(draft.Coupon), eligibility}
		key = hashText(append(conditions, firstText(product, labelKey(draft.Plan)))...)
		planKey = hashText(append(conditions, labelKey(draft.Plan))...)
	}
	observedAt := candidate.CollectedAt
	if kind == "email" && !candidate.PublishedAt.IsZero() {
		observedAt = candidate.PublishedAt
	}
	if document.Official && document.URL != candidate.Document.URL {
		observedAt = now
	}
	name, author := source.Name, candidate.Author
	if document.URL != candidate.Document.URL {
		name, author = merchant.Name, ""
	}
	evidenceURL := canonicalURL(document.URL)
	if kind == "email" {
		evidenceURL = document.URL
	}
	return model.OfferWithEvidence{
		CampaignKey: campaignKey, Title: title,
		Record: model.Offer{
			Key:          key,
			PlanKey:      planKey,
			ProductID:    product,
			MerchantID:   merchant.ID,
			Merchant:     merchant.Name,
			Terms:        draft.OfferTerms,
			ExpiresAt:    expiresAt,
			VerifiedAt:   verifiedAt,
			EvidenceRank: rank,
			Availability: firstText(draft.Availability, "unknown"),
			OffersSeenAt: observedAt,
			ChangedAt:    now,
		},
		Evidence: model.SourceEvidence{
			Key:      hashText(kind, evidenceURL, document.View),
			SourceID: source.ID, View: document.View,
			Kind:         kind,
			Name:         name,
			URL:          document.URL,
			Author:       author,
			Quote:        limitText(quote, 1000),
			SeenAt:       observedAt,
			DocumentHash: hashDocument(document, ""),
		},
	}
}

/*
labelKey
@Description 规范化用于名称或条款匹配的文字。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param name string 待规范化的名称
@Return key string 规范化匹配键
*/
func labelKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.Join(strings.Fields(name), "")
}
