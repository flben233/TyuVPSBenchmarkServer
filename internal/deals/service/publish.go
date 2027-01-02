package service

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
)

/*
Publish
@Description 按持久化的上新截止时间选取候选并创建异步任务，对账时才消费候选版本。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Return err error 失败原因，成功为 nil
@Modify description 导入时中止旧版提取任务。
@Modify description 按来源将候选持久入队，发布由异步任务对账完成。
*/
func (p *Pipeline) Publish(ctx context.Context, now time.Time) error {
	// 本地互斥只覆盖选取、补图和入队；异步执行期间由持久化 TaskClaim 防止重复调度。
	if !p.publishMu.TryLock() {
		return nil
	}
	defer p.publishMu.Unlock()
	ctx, done := p.jobContext(ctx)
	defer done()
	// 一次只取当前上新水位内的有限条目。积压由后续分钟调度继续消化。
	cutoff, err := p.store.Cutoff(ctx, now, p.update)
	if err != nil {
		return err
	}
	pending, err := p.store.ListPendingCandidates(ctx, cutoff, now, 12)
	if err != nil {
		return err
	}
	// 返回成功只表示本轮组批完成，真正写活动发生在 syncOne → applyBatch → Store.Publish。
	return p.batchCandidates(ctx, pending, now.UTC())
}

/*
acceptOffer
@Description 按模型提取结果关联商家、原始文档和推广链接。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param source Source 当前来源配置
@Param candidate model.Candidate 当前候选及其内容版本
@Param document model.Document 匹配引用地址的证据快照
@Param path []string 本条证据已核实的父链
@Param draft extractedOffer 模型提出的报价
@Param now time.Time 本轮处理时间
@Return offer *model.OfferWithEvidence 已通过证据检查的报价，证据不足返回 nil
@Modify description 对已配置固定名称的官网专页统一跨来源活动名。
*/
func (p *Pipeline) acceptOffer(source Source, candidate model.Candidate, document model.Document, path, observed []string, draft extractedOffer, now time.Time) *model.OfferWithEvidence {
	quote := strings.Join(strings.Fields(draft.Quote), " ")
	// 先锁定本条证据的归属，再生成活动和商品键。
	merchant, kind := p.offerOwner(source, candidate, document, draft.Merchant)
	if merchant.Name == "" || strings.TrimSpace(draft.Plan) == "" {
		return nil
	}
	if kind == "website" {
		if name := p.campaignNames[canonicalURL(document.URL)]; name != "" {
			draft.Campaign = name
		}
	}
	host, discovered := p.resolveProduct(source, document, path, observed, kind, &draft, &merchant)
	result := prepareOffer(merchant, kind, source, candidate, document, draft, quote, now)
	// 推广地址只由本次提取生成，独立于复查、商品身份和历史报价使用的直链。
	if merchant.Affiliate != nil && draft.PurchaseURL != "" && draft.AffiliateURL != draft.PurchaseURL {
		aff := merchant.Affiliate
		base, _ := publicURL(aff.URL)
		if u, ok := publicURL(draft.AffiliateURL); ok && base != nil && (sameSite(merchant.Hosts, u.Hostname()) || model.SiteRoot(u.Hostname()) == model.SiteRoot(base.Hostname())) {
			result.Record.AffiliateURL = draft.AffiliateURL
			result.Record.AffiliateVersion = hashText(aff.URL, aff.Rule)
		}
	}
	result.Host, result.Discovered = host, discovered
	result.CheckURLs = sanitizeCheckURLs(draft.CheckURLs, p.communityHosts())
	if draft.Image > 0 {
		result.Evidence.View = "image:" + strconv.Itoa(draft.Image)
	}
	return &result
}

/*
offerOwner
@Description 原帖作者和渠道不能为外链背书；已绑定来源不能借外链发布其他商家的活动。
@Create OpenCode 2026-12-14
@Param source Source 来源
@Param candidate model.Candidate 原始候选
@Param document model.Document 证据快照
@Param name string 商家名称线索
@Return merchant Merchant 归属商家，冲突时为空
@Return kind string 证据类别
*/
func (p *registry) offerOwner(source Source, candidate model.Candidate, document model.Document, name string) (Merchant, string) {
	origin, author := source, candidate.Author
	if document.URL != candidate.Document.URL {
		origin, author = Source{}, ""
	}
	m, kind := p.identifyMerchant(origin, author, document, name)
	if source.Merchant != "" && kind == "community" {
		u, ok := publicURL(document.URL)
		m = p.merchantByID[source.Merchant]
		if !ok || !sameSite(m.Hosts, u.Hostname()) || p.merchantHost[u.Hostname()].ID != "" {
			return Merchant{}, ""
		}
	}
	return m, kind
}

/*
resolveProduct
@Description 从实际访问路径解析商家与购买入口，观察到的新域名不获得官方权限。
@Create OpenCode 2026-12-14
@Param source Source 采集来源
@Param document model.Document 当前引用
@Param path []string 已验证路径
@Param kind string 证据类型
@Param draft *extractedOffer 待清洗的购买链接
@Param owner *Merchant 归属商家
@Return host string 自动登记主机
@Return discovered string 未确认的附加主机
*/
func (p *registry) resolveProduct(source Source, document model.Document, path, observed []string, kind string, draft *extractedOffer, owner *Merchant) (string, string) {
	merchant := *owner
	// 先用商家的注册域归并，商品路径和结算参数原样保留。社区可根据实际页面及链接发现未知商家。
	host, discovered := "", ""
	if kind == "community" && source.Merchant == "" {
		// 纳入本任务实际抓取到的公开页面主机，避免论坛页链接截断导致已抓取的商家域名无法归属。
		sites := append([]string{}, observed...)
		for _, raw := range slices.Concat([]string{document.URL}, document.Links, path) {
			if u, ok := publicURL(raw); ok {
				sites = append(sites, u.Hostname())
			}
		}
		for _, raw := range []string{draft.OfficialURL, document.URL, draft.PurchaseURL} {
			u, ok := publicURL(raw)
			if !ok || !sameSite(sites, u.Hostname()) || sharedHost(u.Hostname()) || sameSite(source.allowedHosts(), u.Hostname()) {
				continue
			}
			if known := p.byRoot[model.SiteRoot(u.Hostname())]; known.ID != "" {
				merchant = known
			} else {
				host = u.Hostname()
				id := AutoID(host)
				merchant = Merchant{ID: id, Name: strings.TrimSpace(draft.Merchant), Hosts: []string{host}, PreviousIDs: p.legacyIDs[id]}
			}
			if target, valid := publicURL(draft.PurchaseURL); !valid || !sameSite(merchant.Hosts, target.Hostname()) {
				draft.PurchaseURL = raw
			}
			break
		}
	}
	// 商家已知时可直接使用同站深链，不要求某一个快照逐字出现完整链接。
	if target, ok := publicURL(draft.PurchaseURL); !ok || !sameSite(merchant.Hosts, target.Hostname()) {
		draft.PurchaseURL = ""
	} else if !slices.Contains(merchant.Hosts, target.Hostname()) {
		discovered = target.Hostname()
	}
	*owner = merchant
	return host, discovered
}

/*
sharedHost
@Description 排除不能独立标识商家的短链、社区与共享跳转站点。
@Create OpenCode 2026-12-14
@Param host string 已校验的主机名
@Return shared bool 是否为共享站点
*/
func sharedHost(host string) bool {
	return slices.Contains([]string{"t.me", "bit.ly", "t.co", "tinyurl.com", "github.com", "linktr.ee"}, strings.TrimPrefix(host, "www."))
}

/*
sameSite
@Description 判断商品链接与来源是否属于同一注册域，公共托管平台按公共后缀表隔离租户。
@Create OpenCode 2026-12-13
@Param hosts []string 已知域名
@Param target string 实际商品域名
@Return ok bool 是否同站
*/
func sameSite(hosts []string, target string) bool {
	root := model.SiteRoot(target)
	return slices.ContainsFunc(hosts, func(h string) bool {
		return model.SiteRoot(h) == root
	})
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
func (p *registry) identifyMerchant(source Source, author string, document model.Document, modelName string) (Merchant, string) {
	// 先按实际证据域名认官网，再按绑定的频道、邮箱或论坛账号认官方发布。
	if document.Official {
		parsed, valid := publicURL(document.URL)
		if valid {
			if owner := p.byRoot[model.SiteRoot(parsed.Hostname())]; owner.ID != "" {
				return owner, "website"
			}
		}
	}
	if source.Merchant != "" && (source.Kind == "telegram" || source.Kind == "email") {
		return p.merchantByID[source.Merchant], source.Kind
	}
	if id := p.accounts[[2]string{source.Forum, strings.ToLower(strings.TrimSpace(author))}]; id != "" {
		return p.merchantByID[id], "merchant_forum"
	}
	// 名称或别名只能帮助归属普通社区分享，不能提高证据等级。
	if id := p.byName[labelKey(modelName)]; id != "" {
		return p.merchantByID[id], "community"
	}
	return Merchant{ID: labelKey(modelName), Name: strings.TrimSpace(modelName)}, "community"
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
	// 证据等级控制覆盖优先级；是否标记已核验另看官网是否给出了实际促销依据。
	rank := 1
	var verifiedAt *time.Time
	if kind == "website" {
		rank = 3
		verifiedAt = &now
	} else if kind != "community" {
		rank = 2
	}
	var expiresAt *time.Time
	if parsed, err := time.Parse(time.RFC3339, draft.ExpiresAt); err == nil {
		expiresAt = &parsed
	}
	product := merchant.productID(draft.PurchaseURL, draft.SKU, document.URL)
	// 同名活动跨年重开时按期次隔离。缺省取首发年份，避免旧帖在新年被重新归类。
	title := firstText(draft.Campaign, draft.Plan)
	edition := draft.Edition
	if edition == "" {
		at := candidate.PublishedAt
		if at.IsZero() {
			at = now
		}
		edition = strconv.Itoa(at.Year())
	}
	// 已关联的活动沿用原始业务键。新套餐也必须属于该活动，不能从本次改写的标题派生。
	if draft.target != nil {
		title, edition = draft.target.Title, draft.target.Edition
	}
	// 活动键不含来源，套餐键不含价格。商家合并只需重算键，不再反复解析链接、时间和证据。
	stockCard := kind == "website" && draft.Availability == "sold_out"
	eligibility := draft.Eligibility
	if eligibility == "all" {
		eligibility = ""
	}
	months := "none"
	if draft.BillingMonths != nil {
		months = strconv.Itoa(*draft.BillingMonths)
	}
	// 详情页可能共用一个配置入口。弱地址标识还需区分同页不同套餐。
	identity := firstText(product, labelKey(draft.Plan))
	if strings.HasPrefix(identity, "url:") {
		identity += ":" + labelKey(draft.Plan)
	}
	keys := func(id string) model.OfferKeys {
		k := model.OfferKeys{Campaign: hashText(id, labelKey(title), labelKey(edition), labelKey(draft.Coupon))}
		if draft.target != nil {
			k.Campaign = draft.target.Key
		}
		if draft.BillingMonths == nil && model.IsInactive(draft.Availability) && product != "" && !stockCard {
			return k
		}
		conditions := []string{k.Campaign, labelKey(draft.Region), months,
			draft.Currency, labelKey(draft.Coupon), eligibility}
		// 同时保留名称键，让不带商品 ID 的公告能与官网商品匹配。
		k.Offer = hashText(append(conditions, identity)...)
		k.Plan = hashText(append(conditions, labelKey(draft.Plan))...)
		return k
	}
	current := keys(merchant.ID)
	var previous []model.OfferKeys
	for _, id := range merchant.PreviousIDs {
		previous = append(previous, keys(id))
	}
	// 邮件按发件时间参与新旧比较；从旧帖子实时访问的官网则按本次核验时间计算。
	observedAt := candidate.CollectedAt
	if kind == "email" && !candidate.PublishedAt.IsZero() {
		observedAt = candidate.PublishedAt
	}
	if document.Official && document.URL != candidate.Document.URL {
		observedAt = now
	}
	// 证据来自下钻页面时不能把原帖作者署给官网，原帖由 batchOffers 另存。
	name, author := source.Name, candidate.Author
	if document.URL != candidate.Document.URL {
		name, author = merchant.Name, ""
	}
	evidenceURL := canonicalURL(document.URL)
	if kind == "email" {
		evidenceURL = document.URL
	}
	return model.OfferWithEvidence{
		CampaignKey: current.Campaign, Title: title, Edition: edition, Previous: previous, Unchanged: draft.Unchanged,
		Record: model.Offer{
			ID:           draft.OfferID,
			Key:          current.Offer,
			PlanKey:      current.Plan,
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
