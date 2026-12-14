package service

import (
	"context"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"golang.org/x/net/publicsuffix"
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
	// 已停用来源的候选不消费，也不让它们每轮都占据查询窗口。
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
	// 返回成功只表示本轮组批完成，真正写活动发生在 syncOne → applyBatch → Store.Publish。
	return p.batchCandidates(ctx, enabled, now.UTC())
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
	// 规范化只用于比较；最终保存证据中出现的真实链接，不能采用模型自行拼接的地址。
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
	discountText  = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?\s*(?:%|折)|优惠码|coupon|promo code|black friday|特价|补货)`)
	moneyPattern  = regexp.MustCompile(`[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?`)
	currencyCode  = regexp.MustCompile(`^[A-Z]{3}$`)
	soldOutText   = regexp.MustCompile(`(?i)(sold[\s-]+out|out of stock|(?:^|[^\w.,])0\s+(?:in stock|available)\b|售罄|缺货|库存[：: ]*0\b)`)
	zeroAvailable = regexp.MustCompile(`(?i)\b0\s+available\b`)
)

/*
acceptOffer
@Description 逐条核对证据、币种账期、库存和商家归属，过滤无法支持的模型输出。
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
func (p *Pipeline) acceptOffer(source Source, candidate model.Candidate, document model.Document, path []string, draft extractedOffer, now time.Time) *model.OfferWithEvidence {
	if strings.TrimSpace(draft.Plan) == "" {
		return nil
	}
	// 文本证据只折叠空白，禁止拼接多段引文。图片引用只能检验编号是否对应实际快照。
	quote := strings.Join(strings.Fields(draft.Quote), " ")
	text := strings.Join(strings.Fields(document.Text), " ")
	fromImage := draft.Image > 0 && draft.Image <= len(document.Images)
	evidence := text
	if fromImage {
		evidence = quote
	}
	if quote == "" || (!fromImage && !strings.Contains(text, quote)) ||
		(draft.Coupon != "" && !strings.Contains(evidence, draft.Coupon)) {
		return nil
	}
	// 首期价必须出现在本条引文中。售罄或结束消息可只更新状态，不沿用未经证实的金额。
	if draft.Price != "" && !containsPrice(quote, draft.Price) {
		if !model.IsInactive(draft.Availability) {
			return nil
		}
		draft.Price = ""
	}
	// 续费条款可能在同页其他段落。核对失败时只清除续费字段，不丢弃可信首期价。
	if draft.RenewalPrice != "" && !containsPrice(text, draft.RenewalPrice) && !(fromImage && containsPrice(quote, draft.RenewalPrice)) {
		draft.RenewalPrice, draft.RenewalCurrency, draft.RenewalMonths = "", "", nil
	}
	// 原帖的作者和渠道只为原帖背书，不能把外链页面变成商家公告。
	origin := source
	author := candidate.Author
	if document.URL != candidate.Document.URL {
		origin, author = Source{}, ""
	}
	merchant, kind := p.identifyMerchant(origin, author, document, draft.Merchant)
	if source.Merchant != "" && kind == "community" {
		// 已绑定的入口只能发布本商家的活动，跨域引用保持低证据等级。
		u, ok := publicURL(document.URL)
		merchant = p.merchantByID[source.Merchant]
		if !ok || !sameSite(merchant.Hosts, u.Hostname()) || p.merchantHost[u.Hostname()].ID != "" {
			return nil
		}
	}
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
	// 发件人认证只证明来源，不能证明优惠可公开复用，发布前还需审查引文和模型结论。
	if kind == "email" && (!draft.PublicPromotion || privateSubject.MatchString(quote) || privateLine.MatchString(quote)) {
		return nil
	}
	// 通用折扣可没有固定套餐价格；普通报价必须同时具备价格、币种及账期。
	general := draft.Price == "" && !model.IsInactive(draft.Availability) && (draft.Coupon != "" || discountText.MatchString(quote))
	if merchant.Name == "" || (draft.Price == "" && !general && !model.IsInactive(draft.Availability)) {
		return nil
	}
	// 库存和有效期是两条独立判断，不能把售罄误作活动结束。
	// 库存数字在同页反复出现，不能借相邻套餐的零库存给当前套餐判售罄。
	if zeroAvailable.MatchString(quote) && (draft.Availability != "sold_out" || !strings.Contains(labelKey(quote), labelKey(draft.Plan))) {
		return nil
	}
	if draft.Availability == "sold_out" && !soldOutText.MatchString(quote) {
		return nil
	}
	if draft.Availability == "expired" && !endedText.MatchString(quote) {
		at, err := time.Parse(time.RFC3339, draft.ExpiresAt)
		if err != nil || at.After(now) {
			return nil
		}
	}
	completeTerms := draft.BillingMonths != nil && *draft.BillingMonths >= 0 &&
		*draft.BillingMonths <= 120 && currencyCode.MatchString(draft.Currency)
	if !completeTerms && !general && !model.IsInactive(draft.Availability) {
		return nil
	}
	if !completeTerms {
		draft.BillingMonths = nil
	}
	// 实际下钻到的页面可以作为未知商家线索；原帖只能引用其真实链接。
	draft.PurchaseURL = findPurchaseURL(draft.PurchaseURL, document)
	host := ""
	if kind == "community" && source.Merchant == "" {
		anchor := observedLink(document.Links, draft.OfficialURL)
		if len(path) > 0 {
			anchor = document.URL
			// 引文在商品子站时，可沿确实经过的同站官网归并，不能借用同批其他商家的 URL。
			if home, ok := publicURL(observedLink(path, draft.OfficialURL)); ok {
				page, valid := publicURL(document.URL)
				if valid && sameSite([]string{home.Hostname()}, page.Hostname()) && !slices.Contains(source.allowedHosts(), home.Hostname()) {
					anchor = home.String()
				}
			}
		} else if anchor == "" && len(merchant.Hosts) == 0 {
			anchor = draft.PurchaseURL
		}
		// 原文中的购买入口可以标识商家，但不能因此获得页面访问或试券权限。
		if u, ok := publicURL(anchor); ok && !sharedHost(u.Hostname()) && !slices.Contains(source.allowedHosts(), u.Hostname()) && (verificationPage(u) || anchor == draft.PurchaseURL) {
			if known := p.merchantHost[u.Hostname()]; known.ID != "" {
				merchant = known
			} else {
				// 新域名只用于归并和追踪，不进入官方索引。商家 ID 优先沿用已知的 www 变体。
				host = u.Hostname()
				id := autoID(host)
				merchant = Merchant{ID: id, Name: strings.TrimSpace(draft.Merchant), Hosts: []string{host}, PreviousIDs: p.settings.legacyIDs[id]}
				if known := p.merchantByID[merchant.ID]; known.ID != "" && autoID(known.Hosts[0]) == merchant.ID {
					merchant, host = known, ""
				}
			}
			if target, valid := publicURL(draft.PurchaseURL); !valid || !sameSite(merchant.Hosts, target.Hostname()) {
				draft.PurchaseURL = u.String()
				if len(path) > 0 {
					draft.PurchaseURL = document.URL
				}
			}
		}
	}
	// 同站商品子域可以保留为候选；未经人工确认不得用于 AFF 或试券。
	discovered := ""
	if u, ok := publicURL(draft.PurchaseURL); ok && !slices.Contains(merchant.Hosts, u.Hostname()) {
		if sameSite(merchant.Hosts, u.Hostname()) && p.merchantHost[u.Hostname()].ID == "" {
			discovered = u.Hostname()
		} else {
			draft.PurchaseURL = ""
		}
	}
	result := prepareOffer(merchant, kind, source, candidate, document, draft, quote, now)
	// 商家合并后继续用原期次匹配历史活动，避免已下架的活动以新身份复活。
	for _, id := range merchant.PreviousIDs {
		merchant.ID = id
		old := prepareOffer(merchant, kind, source, candidate, document, draft, quote, now)
		result.Previous = append(result.Previous, model.OfferKeys{Campaign: old.CampaignKey, Offer: old.Record.Key, Plan: old.Record.PlanKey})
	}
	result.Host = host
	result.Discovered = discovered
	if fromImage {
		result.Evidence.View = "image:" + strconv.Itoa(draft.Image)
	}
	return &result
}

/*
sharedHost
@Description 排除不能独立标识商家的短链、社区与共享跳转站点。
@Create OpenCode 2026-12-14
@Param host string 已校验的主机名
@Return shared bool 是否为共享站点
*/
func sharedHost(host string) bool {
	return slices.Contains([]string{"t.me", "bit.ly", "t.co", "tinyurl.com", "github.com", "linktr.ee", "nodeseek.com", "lowendtalk.com"}, strings.TrimPrefix(host, "www."))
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
	root, err := publicsuffix.EffectiveTLDPlusOne(target)
	return err == nil && slices.ContainsFunc(hosts, func(h string) bool {
		return h == root || strings.HasSuffix(h, "."+root)
	})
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
	if !decimalPrice.MatchString(price) {
		return false
	}
	value, ok := new(big.Rat).SetString(price)
	if !ok || value.Sign() < 0 {
		return false
	}
	// 按完整数字比较，允许千分位和不同小数位，避免 9.99 命中 19.99。
	for _, match := range moneyPattern.FindAllString(text, -1) {
		if candidate, ok := new(big.Rat).SetString(strings.ReplaceAll(match, ",", "")); ok && candidate.Cmp(value) == 0 {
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
	// 先按实际证据域名认官网，再按绑定的频道、邮箱或论坛账号认官方发布。
	if document.Official {
		parsed, valid := publicURL(document.URL)
		if valid {
			if owner := p.merchantHost[parsed.Hostname()]; owner.ID != "" {
				return owner, "website"
			}
		}
	}
	if source.Merchant != "" && (source.Kind == "telegram" || source.Kind == "email") {
		return p.merchantByID[source.Merchant], source.Kind
	}
	for _, merchant := range p.settings.Merchants {
		if author != "" && slices.ContainsFunc(merchant.ForumAccounts[source.Forum], func(account string) bool {
			return strings.EqualFold(strings.TrimSpace(account), strings.TrimSpace(author))
		}) {
			return merchant, "merchant_forum"
		}
	}
	// 名称或别名只能帮助归属普通社区分享，不能提高证据等级。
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
	// 官网活动页本身可作购买入口，社区帖子和频道消息不能用这个兜底。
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
	// 证据等级控制覆盖优先级；是否标记已核验另看官网是否给出了实际促销依据。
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
	// SKU 必须能在原文或已核实的商品链接中找到，不能直接使用模型构造的标识。
	if draft.SKU != "" && !strings.Contains(document.Text, draft.SKU) && !strings.Contains(draft.PurchaseURL, draft.SKU) {
		draft.SKU = ""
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
	campaignKey := hashText(merchant.ID, labelKey(title), labelKey(edition), labelKey(draft.Coupon))
	// 活动键不含来源，套餐键不含价格。这样跨来源可合并，调价也能沿用原套餐的历史。
	// 官网同时给出套餐名与零库存时可首次登记补货；仅有商品 ID 的通知仍只能更新旧记录。
	var key, planKey string
	stockCard := kind == "website" && draft.Availability == "sold_out" && strings.Contains(labelKey(quote), labelKey(draft.Plan))
	if draft.BillingMonths != nil || !model.IsInactive(draft.Availability) || product == "" || stockCard {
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
		// 同时保留名称键，让不带商品 ID 的公告能与官网商品匹配。
		identity := firstText(product, labelKey(draft.Plan))
		// 详情页可能共用一个配置入口。弱地址标识还需区分同页不同套餐。
		if strings.HasPrefix(identity, "url:") {
			identity += ":" + labelKey(draft.Plan)
		}
		key = hashText(append(conditions, identity)...)
		planKey = hashText(append(conditions, labelKey(draft.Plan))...)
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
