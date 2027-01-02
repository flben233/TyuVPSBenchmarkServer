// Package store 管理优惠业务的 SQLite 事务和查询。
package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	reports "VPSBenchmarkBackend/internal/report/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store 优惠模块的数据访问入口及生命周期时长。
type Store struct {
	db                 *gorm.DB      // SQLite 数据库连接
	Recheck, HideAfter time.Duration // 复查间隔和暂时隐藏阈值
}

/*
Open
@Description 初始化优惠业务表并设置默认复查和隐藏间隔。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param db *gorm.DB 共用 SQLite 连接
@Return store *Store 优惠数据访问入口
@Return err error 失败原因，成功为 nil
@Modify description 建立清单表并移除旧报价转换流程。
@Modify description 初始化 Agent 任务及逐项占用表。
*/
func Open(db *gorm.DB) (*Store, error) {
	if err := db.AutoMigrate(&model.SourceRegistry{}, &model.Candidate{}, &model.SourceProgress{}, &model.Schedule{}, &model.Offer{}, &model.SourceEvidence{}, &model.Campaign{}, &model.PricePoint{}, &model.Vendor{}, &model.Audit{}, &model.AgentTask{}, &model.TaskClaim{}); err != nil {
		return nil, err
	}
	return &Store{db: db, Recheck: 6 * time.Hour, HideAfter: 7 * 24 * time.Hour}, nil
}

/*
Publish
@Description 在同一事务中认领候选版本并写入活动、明细和证据。已变更或已停用的候选不会发布。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Param items []model.OfferWithEvidence 通过核验的报价与证据
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Publish(ctx context.Context, candidate model.Candidate, items []model.OfferWithEvidence) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// TaskClaim 防止重复入队，这里的条件更新防止重复消费某一版内容。
		// 先推进 ProcessedHash，后续任一报价写入失败都会一起回滚；合法跳过则只推进版本。
		disabled := tx.Model(&model.SourceProgress{}).Select("source_id").Where("disabled")
		claim := tx.Model(&model.Candidate{}).Where("key = ? AND hash = ? AND processed_hash <> ? AND source_id NOT IN (?)", candidate.Key, candidate.Hash, candidate.Hash, disabled).Update("processed_hash", candidate.Hash)
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		// 同一候选可包含多个活动及套餐，每份报价独立匹配已有业务记录。
		for _, item := range items {
			if err := s.saveOffer(tx, item); err != nil {
				return err
			}
		}
		// 只有非空报价才更新发现时间，不能把普通轮询成功算成发现新优惠。
		if i := slices.IndexFunc(items, func(o model.OfferWithEvidence) bool { return !o.Unchanged }); i >= 0 {
			if err := tx.Model(&model.SourceProgress{}).Where("source_id = ?", candidate.SourceID).Update("last_discovery", items[i].Record.ChangedAt).Error; err != nil {
				return err
			}
			return cleanup(tx)
		}
		return nil
	})
}

/*
saveOffer
@Description 先按活动判重，再在活动内匹配套餐，避免同一商品跨期覆盖或复活已下架活动。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param item model.OfferWithEvidence 待保存条目
@Return err error 失败原因，成功为 nil
*/
func (s *Store) saveOffer(tx *gorm.DB, item model.OfferWithEvidence) error {
	o := &item.Record
	// 社区来源可能没有绑定商家，需要对提取后确定的商家再检查一次停用开关。
	var vendor model.Vendor
	if o.MerchantID != "" {
		if err := tx.Where("id = ?", o.MerchantID).Limit(1).Find(&vendor).Error; err != nil {
			return err
		}
		if vendor.Disabled || item.Host != "" && vendor.ID != "" && model.SiteRoot(vendor.Host) != model.SiteRoot(item.Host) {
			return nil
		}
		if vendor.ID != "" {
			o.Merchant = vendor.Name
		}
	}
	// 先确定活动和商家，再在活动内匹配套餐。所有写入仍由 Publish 一次提交。
	c, err := s.offerCampaign(tx, &item)
	if err != nil || c == nil {
		return err
	}
	if err := rememberVendor(tx, vendor, c, item.Host, item.Discovered); err != nil {
		return err
	}
	o.CampaignID = c.ID
	matches, err := matchOffers(tx, *o)
	// 显式引用不可降级为插入或覆盖其它活动中的同号套餐。
	if err == nil && o.ID != 0 && len(matches) != 1 {
		return fmt.Errorf("deals: invalid offer reference %d", o.ID)
	}
	if err != nil || len(matches) > 1 || (len(matches) == 0 && o.Key == "") {
		return err
	}
	// 弱证据仍挂到已匹配的套餐，但不改变报价、活动状态或比价历史。
	now := o.ChangedAt
	if !item.Unchanged && (len(matches) == 0 || mergeOffer(o, matches[0])) {
		if err := tx.Save(o).Error; err != nil {
			return err
		}
		if err := updateCampaign(tx, c, *o, now); err != nil {
			return err
		}
		if err := recordPrice(tx, *o, item.Evidence.Kind, c.Method); err != nil {
			return err
		}
	}
	// 来源记录挂到套餐 ID，而非活动 ID。同一份官网报价可同时保留引导到它的社区原帖。
	for _, e := range append(item.Additional, item.Evidence) {
		e.DealID = o.ID
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&e).Error; err != nil {
			return err
		}
	}
	return nil
}

/*
offerCampaign
@Description 按现用键和历史键确定活动；过期、倒序或无权恢复的报价不参与归并。
@Create OpenCode 2026-12-14
@Param tx *gorm.DB 发布事务
@Param item *model.OfferWithEvidence 命中历史活动时同步沿用其套餐键
@Return campaign *model.Campaign 可更新的活动，nil 表示忽略
@Return err error 数据库错误
*/
func (s *Store) offerCampaign(tx *gorm.DB, item *model.OfferWithEvidence) (*model.Campaign, error) {
	o := &item.Record
	now := o.ChangedAt
	var c model.Campaign
	if err := tx.Where("key = ?", item.CampaignKey).Limit(1).Find(&c).Error; err != nil {
		return nil, err
	}
	for _, old := range item.Previous {
		if c.ID != 0 {
			break
		}
		if err := tx.Where("key = ? AND merchant_id = ?", old.Campaign, o.MerchantID).Limit(1).Find(&c).Error; err != nil {
			return nil, err
		}
		if c.ID != 0 {
			o.Key, o.PlanKey = old.Offer, old.Plan
		}
	}
	if c.ID == 0 {
		// 仅含商品 ID 的状态通知和已结束的活动只能更新历史记录，不能据此创建新活动。
		if o.Key == "" || o.Availability == "expired" || (o.ExpiresAt != nil && !o.ExpiresAt.After(now)) {
			return nil, nil
		}
		// 首次发现即启动隐藏和停追计时。是否真正核验过由 Verified 单独表示。
		c = model.Campaign{Key: item.CampaignKey, Title: item.Title, Edition: item.Edition, Merchant: o.Merchant, MerchantID: o.MerchantID, FirstSeen: now, Confirmed: now, Changed: now, State: model.Active, NextCheck: now.Add(s.Recheck), CheckURLs: item.CheckURLs, LastAIReview: &now}
		return &c, tx.Create(&c).Error
	}
	// 旧帖重发不能复活终态，也不能用早于最近核验的消息或未经核验的补货传言覆盖复查。
	older := c.Checked != nil && c.Verified != nil && o.OffersSeenAt.Before(*c.Verified)
	unverifiedRestock := c.State == model.Stock && o.VerifiedAt == nil && !model.IsInactive(o.Availability)
	if c.Terminal() || older || unverifiedRestock {
		return nil, nil
	}
	// 已有活动收到新的监控链接时更新列表并重置指纹，由事务外重新计算基准值。
	if len(item.CheckURLs) > 0 && !slices.Equal(c.CheckURLs, item.CheckURLs) {
		c.CheckURLs = item.CheckURLs
		c.ReviewHash = ""
		c.LastAIReview = &now
		if err := tx.Model(&c).Select("CheckURLs", "ReviewHash", "LastAIReview").Updates(&c).Error; err != nil {
			return nil, err
		}
	}
	return &c, nil
}

/*
rememberVendor
@Description 记录新商家和候选域名，不授予官网权限。
@Create OpenCode 2026-12-14
@Param tx *gorm.DB 发布事务
@Param vendor model.Vendor 已有档案或零值
@Param c *model.Campaign 已匹配的活动，保留原商家名称
@Param host string 自动登记主机
@Param discovered string 候选附加主机
@Return err error 数据库错误
*/
func rememberVendor(tx *gorm.DB, vendor model.Vendor, c *model.Campaign, host, discovered string) error {
	if host != "" && vendor.ID == "" {
		// 只有通过来源归属校验的未知商家才带 Host。自动登记绝不能更新已有商家的人工设置。
		vendor = model.Vendor{ID: c.MerchantID, Name: c.Merchant, Host: host}
		if err := tx.Create(&vendor).Error; err != nil {
			return err
		}
		if err := reports.SyncMerchants(tx, "", ""); err != nil {
			return err
		}
	}
	// 观察值不写入授权域名，且限制单商家候选数。
	if discovered != "" && vendor.ID != "" && len(vendor.Discovered) < 32 && !slices.Contains(vendor.Discovered, discovered) {
		vendor.Discovered = append(vendor.Discovered, discovered)
		return tx.Model(&vendor).Select("Discovered").Updates(&vendor).Error
	}
	return nil
}

/*
matchOffers
@Description 在同一活动内查找可复用套餐，保留第二条匹配用于识别歧义。
@Create OpenCode 2026-12-14
@Param tx *gorm.DB 发布事务
@Param o model.Offer 带活动 ID 的报价
@Return matches []model.Offer 至多两条候选
@Return err error 数据库错误
*/
func matchOffers(tx *gorm.DB, o model.Offer) ([]model.Offer, error) {
	var matches []model.Offer
	q := tx.Where("campaign_id = ?", o.CampaignID)
	if o.ID != 0 {
		q = q.Where("id = ? AND merchant_id = ?", o.ID, o.MerchantID)
	} else if o.Key == "" || o.Terms.BillingMonths == nil && o.Availability == "sold_out" && o.ProductID != "" {
		// 缺少账期的状态通知只能按商品和可选地区查找，下面要求唯一命中。
		q = q.Where("product_id = ?", o.ProductID)
		if o.Terms.Region != "" {
			q = q.Where("region = ?", o.Terms.Region)
		}
	} else {
		// 配置变更可能使同一原始链接提取出不同标识，必须同时匹配套餐名与结算条件才能沿用旧键。
		q = q.Where("key = ? OR (plan_key = ? AND (product_id = '' OR product_id = ? OR ? = '' OR (purchase_url <> '' AND purchase_url = ?)))", o.Key, o.PlanKey, o.ProductID, o.ProductID, o.Terms.PurchaseURL)
	}
	// 只需要区分零条、唯一命中和有歧义三种情况。有歧义时不能猜测要更新哪个套餐。
	if err := q.Limit(2).Find(&matches).Error; err != nil {
		return nil, err
	}
	// 首次只看到售罄卡片时没有账期。补货后的第一份完整报价应复用该明细，避免留下永久缺货的副本。
	if o.ID == 0 && len(matches) == 0 && o.Terms.BillingMonths != nil && o.Terms.Price != "" && !model.IsInactive(o.Availability) {
		if err := tx.Where(`campaign_id = ? AND availability = 'sold_out' AND billing_months IS NULL
			AND price = '' AND plan = ? AND region = ? AND (product_id = '' OR product_id = ? OR ? = '')`,
			o.CampaignID, o.Terms.Plan, o.Terms.Region, o.ProductID, o.ProductID).Limit(2).Find(&matches).Error; err != nil {
			return nil, err
		}
	}
	return matches, nil
}

/*
mergeOffer
@Description 绑定已有套餐 ID，只有证据不降级且不倒序时才合并报价。
@Create OpenCode 2026-12-14
@Param o *model.Offer 本次报价
@Param old model.Offer 唯一匹配的历史套餐
@Return replace bool 是否写入报价及比价历史
*/
func mergeOffer(o *model.Offer, old model.Offer) bool {
	o.ID = old.ID
	if o.EvidenceRank < old.EvidenceRank || o.OffersSeenAt.Before(old.OffersSeenAt) {
		return false
	}
	// 保留稳定键和已有商品信息；状态通知没有价格时，不用残缺条款擦掉原报价。
	o.Key = old.Key
	o.PlanKey = cmp.Or(o.PlanKey, old.PlanKey)
	// 历史商品标识参与比价键。同一商品新增识别线索时保留旧标识，避免截断价格历史。
	o.ProductID = cmp.Or(old.ProductID, o.ProductID)
	o.Terms.PurchaseURL = cmp.Or(o.Terms.PurchaseURL, old.Terms.PurchaseURL)
	if o.Availability == "unknown" {
		o.Availability = old.Availability
	}
	if o.Terms.Price == "" && old.Terms.Price != "" {
		o.Terms = old.Terms
		o.PlanKey = old.PlanKey
		o.AffiliateURL, o.AffiliateVersion = old.AffiliateURL, old.AffiliateVersion
	}
	// 重复核验可以刷新确认时间，但不能让内容未变的活动反复排到列表顶部。
	if reflect.DeepEqual(o.Terms, old.Terms) && o.Availability == old.Availability {
		o.ChangedAt = old.ChangedAt
	}
	return true
}

/*
updateCampaign
@Description 用已写入的报价更新活动有效期、库存和修订号。
@Create OpenCode 2026-12-14
@Param tx *gorm.DB 发布事务
@Param c *model.Campaign 所属活动
@Param o model.Offer 已合并的套餐
@Param now time.Time 本次观察时间，独立于套餐的最后变化时间
@Return err error 活动写入错误
*/
func updateCampaign(tx *gorm.DB, c *model.Campaign, o model.Offer, now time.Time) error {
	if o.ChangedAt.After(c.Changed) {
		c.Changed = o.ChangedAt
	}
	// 新鲜的官网证据能恢复暂时隐藏的活动。普通转载不会延长未核验活动的展示期限。
	if o.VerifiedAt != nil && (c.Checked == nil || !o.OffersSeenAt.Before(*c.Checked)) {
		c.Verified = o.VerifiedAt
		c.Method = "website"
		c.Confirmed = now
		c.ReviewFailures = 0
		if c.State == model.Hidden {
			c.State = model.Active
		}
	}
	// 已核验活动的截止时间只接受核验过的更新。普通社区消息无权直接结束整场活动。
	if o.ExpiresAt != nil && (c.Verified == nil || o.VerifiedAt != nil) {
		c.ExpiresAt = o.ExpiresAt
	}
	if o.Availability == "expired" && o.EvidenceRank >= 2 {
		c.State = model.Ended
		c.Reason = "活动已结束"
	}
	// 先汇总库存再递增修订号，使使用旧套餐快照的在途复查结果失效。
	if err := refreshStock(tx, c); err != nil {
		return err
	}
	c.RetryMode = ""
	c.Revision++
	return tx.Save(c).Error
}

/*
refreshStock
@Description 仅在全部明细售罄时隐藏活动；部分售罄仍展示并追踪补货。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param c *model.Campaign 当前活动
@Return err error 失败原因，成功为 nil
*/
func refreshStock(tx *gorm.DB, c *model.Campaign) error {
	// 终态优先于库存，避免已过期的活动因有货自动恢复。
	if c.Terminal() {
		c.TrackStock = false
		return nil
	}
	var total, sold int64
	q := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID)
	if err := q.Count(&total).Error; err != nil {
		return err
	}
	if err := q.Where("availability = 'sold_out'").Count(&sold).Error; err != nil {
		return err
	}
	// 部分售罄只开追踪；全部售罄才进入 stock。补货只恢复 stock，不绕过 hidden 的核验要求。
	c.TrackStock = sold > 0
	if sold > 0 && total == sold {
		c.State = model.Stock
	} else if c.State == model.Stock && total > sold {
		c.State = model.Active
	}
	return nil
}

/*
comparison
@Description 定义价格可比范围。无法确定同款配置时只比较当前明细的历史。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param o model.Offer 套餐明细
@Return key string 价格历史分组键
*/
func comparison(o model.Offer) string {
	// 比价不绑定活动期次，但必须是同一商品和相同结算条件。缺少配置及商品 ID 时仅与自身比较。
	t := o.Terms
	id := cmp.Or(o.ProductID, t.Plan)
	if strings.HasPrefix(o.ProductID, "url:") {
		id += ":" + t.Plan
	}
	if t.Configuration == "" && o.ProductID == "" {
		id = fmt.Sprintf("offer:%d", o.ID)
	}
	key, _ := json.Marshal([]any{o.MerchantID, id, t.Configuration, t.Region, t.Currency, t.BillingMonths, t.Eligibility, t.Conditions, t.RenewalCurrency, t.RenewalMonths, t.Coupon})
	return string(key)
}

/*
recordPrice
@Description 仅当可购买报价的比较口径、首付或续费发生变化时追加历史点。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param o model.Offer 套餐明细
@Param source string 价格证据来源
@Param method string 核验方式
@Return err error 失败原因，成功为 nil
*/
func recordPrice(tx *gorm.DB, o model.Offer, source, method string) error {
	// 没有可购买报价时不记价格点，防止把缺货、失效或空价格误读为降价。
	if o.Terms.Price == "" || model.IsInactive(o.Availability) {
		return nil
	}
	var last model.PricePoint
	key := comparison(o)
	if err := tx.Where("offer_id = ?", o.ID).Order("id DESC").Limit(1).Find(&last).Error; err != nil {
		return err
	}
	// 只和最后一条比较。价格从 A 到 B 再回 A 时，第三个点仍然要保留。
	if last.Comparison == key && last.Price == o.Terms.Price && last.Renewal == o.Terms.RenewalPrice {
		return nil
	}
	return tx.Create(&model.PricePoint{Comparison: key, OfferID: o.ID, CampaignID: o.CampaignID, At: o.ChangedAt, Price: o.Terms.Price, Renewal: o.Terms.RenewalPrice, Source: source, Method: method}).Error
}

/*
ListCampaigns
@Description 按明细条件筛选活动，再按活动分页，排除过期和应隐藏的记录。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param f request.ListDealsRequest 列表筛选与分页条件
@Param now time.Time 本轮处理时间
@Return rows []model.Campaign 符合条件的活动
@Return total int64 匹配条件的活动总数
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ListCampaigns(ctx context.Context, f request.ListDealsRequest, now time.Time) ([]model.Campaign, int64, error) {
	db := s.db.WithContext(ctx)
	// 区域、账期等条件先落在同一个套餐上，再查询所属活动。
	q := db.Model(&model.Offer{})
	if f.Keyword != "" {
		p := containsPattern(f.Keyword)
		q = q.Where(`(merchant LIKE ? ESCAPE '\' OR plan LIKE ? ESCAPE '\' OR configuration LIKE ? ESCAPE '\' OR coupon LIKE ? ESCAPE '\' OR campaign_id IN (?))`, p, p, p, p, db.Model(&model.Campaign{}).Select("id").Where(`title LIKE ? ESCAPE '\'`, p))
	}
	if f.Region != "" {
		q = q.Where(`region LIKE ? ESCAPE '\'`, containsPattern(f.Region))
	}
	if f.BillingMonths != nil {
		q = q.Where("billing_months = ?", *f.BillingMonths)
	}
	// 查询时再次检查截止时间和隐藏窗口，即使分钟任务还没推进状态也不展示过期活动。
	q = db.Model(&model.Campaign{}).Where("state = ? AND (expires_at IS NULL OR expires_at > ?) AND confirmed > ? AND id IN (?)", model.Active, now.UTC(), now.UTC().Add(-s.HideAfter), q.Select("campaign_id"))
	if f.MerchantID != "" {
		q = q.Where("merchant_id = ?", f.MerchantID)
	}
	q = filterSource(db, q, f.Source)
	if f.GroupBy == "merchant" {
		return merchantPage(db, q, f.Page, f.PageSize)
	}
	return campaignPage(q.Order("first_seen DESC, id DESC"), f.Page, f.PageSize)
}

/*
filterSource
@Description 来源筛选按活动判断：任一套餐具备该来源证据即可，展示时仍加载整场活动。
@Create OpenCode 2026-12-16
*/
func filterSource(db, q *gorm.DB, source string) *gorm.DB {
	if source != "" {
		ids := db.Model(&model.SourceEvidence{}).Select("deal_id").Where("kind = ?", source)
		q = q.Where("id IN (?)", db.Model(&model.Offer{}).Select("campaign_id").Where("id IN (?)", ids))
	}
	return q
}

/*
merchantPage
@Description 按商家最新活动的首次发现时间分页，仅加载每家最新两场活动的明细。
@Create OpenCode 2026-12-16
*/
func merchantPage(db, q *gorm.DB, page, size int) ([]model.Campaign, int64, error) {
	var total int64
	if err := q.Session(&gorm.Session{}).Distinct("merchant_id").Count(&total).Error; err != nil {
		return nil, 0, err
	}
	// 同一商家只占一个分页名额，复查、价格变化不会改变商家或活动的排名。
	ranked := q.Select(`*, COUNT(*) OVER (PARTITION BY merchant_id) AS merchant_total,
		MAX(first_seen) OVER (PARTITION BY merchant_id) AS latest,
		ROW_NUMBER() OVER (PARTITION BY merchant_id ORDER BY first_seen DESC, id DESC) AS position`)
	previews := db.Table("(?) AS ranked", ranked).
		Select("*, DENSE_RANK() OVER (ORDER BY latest DESC, merchant_id) AS merchant_rank").
		Where("position <= 2")
	var rows []model.Campaign
	err := db.Table("(?) AS previews", previews).
		Where("merchant_rank BETWEEN ? AND ?", (page-1)*size+1, page*size).
		Order("merchant_rank, position").Find(&rows).Error
	return rows, total, err
}

/*
campaignPage
@Description 在调用方的可见范围内按指定顺序计数并分页。
@Create OpenCode 2026-12-14
*/
func campaignPage(q *gorm.DB, page, size int) ([]model.Campaign, int64, error) {
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.Campaign
	err := q.Offset((page - 1) * size).Limit(size).Find(&rows).Error
	return rows, total, err
}

/*
containsPattern
@Description 转义 SQLite 通配符后构造字面量子串查询。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param s string 需按字面量匹配的关键词
@Return pattern string 转义后的 LIKE 模式
*/
func containsPattern(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

/*
Options
@Description 按活动 ID 批量查询套餐明细。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param ids []uint 活动 ID 列表
@Return options []model.Offer 对应活动的明细
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Options(ctx context.Context, ids []uint) ([]model.Offer, error) {
	var rows []model.Offer
	err := s.db.WithContext(ctx).Where("campaign_id IN ?", ids).Order("id").Find(&rows).Error
	return rows, err
}

/*
ListEvidence
@Description 按套餐明细 ID 批量读取来源证据，最近观察的排在前面。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param ids []uint 套餐明细 ID 列表
@Return evidence []model.SourceEvidence 对应明细的证据
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ListEvidence(ctx context.Context, ids []uint) ([]model.SourceEvidence, error) {
	var rows []model.SourceEvidence
	err := s.db.WithContext(ctx).Where("deal_id IN ?", ids).Order("seen_at DESC").Find(&rows).Error
	return rows, err
}

/*
History
@Description 按比较键汇总同款历史，再按当前明细 ID 返回。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param options []model.Offer 当前套餐明细
@Return history map[uint][]model.PricePoint 按明细 ID 归组的历史价格
@Return err error 失败原因，成功为 nil
*/
func (s *Store) History(ctx context.Context, options []model.Offer) (map[uint][]model.PricePoint, error) {
	// 批量读取所有可比记录，可覆盖同条件的往期活动；结果再按当前套餐 ID 分发给响应层。
	var keys []string
	for _, o := range options {
		if o.Terms.Price != "" {
			keys = append(keys, comparison(o))
		}
	}
	var rows []model.PricePoint
	if err := s.db.WithContext(ctx).Where("comparison IN ?", keys).Order("at DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	// 沿用数据库的时间倒序，同一比较键下的多个套餐共享同一组历史。
	grouped := map[string][]model.PricePoint{}
	for _, p := range rows {
		grouped[p.Comparison] = append(grouped[p.Comparison], p)
	}
	result := map[uint][]model.PricePoint{}
	for _, o := range options {
		result[o.ID] = grouped[comparison(o)]
	}
	return result, nil
}
