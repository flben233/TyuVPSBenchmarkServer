package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

// registry 按配置版本整体替换，运行时不再持有旧格式商家清单。
type registry struct {
	sources       Settings             // 仅含来源的导出快照
	feeds         []Source             // 按清单顺序绑定商家后的来源
	sourceByID    map[string]Source    // 来源和人工复查工作流
	merchantByID  map[string]Merchant  // 授权商家资料
	merchantHost  map[string]Merchant  // 官方主机
	byRoot        map[string]Merchant  // 同一注册域的商家归属
	byName        map[string]string    // 名称和别名只用于社区归属
	accounts      map[[2]string]string // 已确认的论坛和发布账号
	legacyIDs     map[string][]string  // 未确认商家的旧键，不授予官方身份
	campaignNames map[string]string    // 单活动专页固定名称
	versions      map[string]string    // 包含商家授权和工作流的任务指纹
}

/*
loadRegistry
@Description 启动时只恢复已提交的版本。显式配置也走相同的导入路径，便于离线回放。
@Create OpenCode 2026-12-12 20:11:26
@Param initial Settings 预览或测试指定的初始配置
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) loadRegistry(initial Settings) error {
	ctx := context.Background()
	row, err := p.store.Registry(ctx)
	if err != nil {
		return err
	}
	// 新库允许空清单。推理强度是独立设置，即使还没导入来源也要恢复。
	settings := Settings{Sources: []Source{}}
	p.reasoningEffort = row.ReasoningEffort
	if row.Content != "" {
		settings, err = ParseSettings([]byte(row.Content))
		if err != nil {
			return err
		}
	}
	p.jobs, p.stopJobs = context.WithCancel(ctx)
	// 旧论坛使用站点特定主题 ID，升级到通用 RSS 后靠原帖地址复用已有进度。
	var feeds []string
	for _, s := range settings.Sources {
		if s.Kind == "rss" || s.Kind == "forum" {
			feeds = append(feeds, s.ID)
		}
	}
	if err := p.store.BackfillFeedURLs(ctx, feeds, canonicalURL); err != nil {
		return err
	}
	if err := p.normalizeVendors(ctx); err != nil {
		return err
	}
	// 旧快照的商家详情和渠道绑定在同一 SQLite 事务中迁移，不重置已采集的游标。
	if settings.Merchants != nil {
		if err = p.replaceSettings(ctx, 0, settings); err != nil {
			return err
		}
	} else {
		// 纯来源快照启动时只读恢复，避免无意义的全表写入和更新时间变化。
		rows, err := p.store.Vendors(ctx)
		if err != nil {
			return err
		}
		p.registry, _, err = sourceRegistry(settings, rows)
		if err != nil {
			return err
		}
	}
	// 两个 nil 表示沿用数据库；显式空数组表示要求清空。
	if initial.Sources != nil || initial.Merchants != nil {
		if initial.Sources == nil {
			initial.Sources = []Source{}
		}
		if err = p.replaceSettings(ctx, 0, initial); err != nil {
			return err
		}
	}
	// 旧库仅补关联一次；导入和重启均不应反复猜测仍有歧义的历史商家。
	if row.ID != 0 && !row.VendorsMigrated {
		if err = p.restoreLegacyVendors(ctx); err != nil {
			return err
		}
		return p.store.MarkVendorsMigrated(ctx)
	}
	return nil
}

// 带空格的内部标识不会与导入的来源 ID 冲突。人工录入的活动仅访问已登记商家的公开链接。
const manualReview = "manual review"

/*
index
@Description 一次性生成查找表和授权指纹。按稳定 ID 顺序保留重名时的原有优先级。
@Create OpenCode 2026-12-12 20:11:26
@Param merchants []Merchant 已确认商家，按 ID 排序
*/
func (p *registry) index(merchants []Merchant) {
	p.sourceByID = make(map[string]Source, len(p.feeds))
	p.sourceByID[manualReview] = Source{ID: manualReview, Kind: "manual"}
	p.campaignNames = make(map[string]string)
	p.merchantByID = make(map[string]Merchant, len(merchants))
	p.merchantHost = make(map[string]Merchant)
	p.byRoot = make(map[string]Merchant)
	p.byName, p.accounts = map[string]string{}, map[[2]string]string{}
	// 专页名称按规范化 URL 共享，社区帖跟进同一官网时也能归并到同一活动。
	for _, s := range p.feeds {
		p.sourceByID[s.ID] = s
		if s.CampaignName != "" {
			p.campaignNames[canonicalURL(s.URL)] = s.CampaignName
		}
	}
	// 所有确认的域名均可归属官网；仅见于外链的主机不进入这个索引。
	for _, m := range merchants {
		p.merchantByID[m.ID] = m
		for _, host := range m.Hosts {
			p.merchantHost[host] = m
			root := model.SiteRoot(host)
			if p.byRoot[root].ID == "" {
				p.byRoot[root] = m
			}
		}
		for _, name := range slices.Concat([]string{m.Name, m.ID}, m.Aliases) {
			if k := labelKey(name); k != "" && p.byName[k] == "" {
				p.byName[k] = m.ID
			}
		}
		for forum, names := range m.ForumAccounts {
			for _, name := range names {
				key := [2]string{forum, strings.ToLower(strings.TrimSpace(name))}
				if key[1] != "" && p.accounts[key] == "" {
					p.accounts[key] = m.ID
				}
			}
		}
	}
	// 维持在途任务的哈希格式，避免每次轮询重新序列化全部商家。
	p.versions = make(map[string]string, len(p.sourceByID))
	for id, s := range p.sourceByID {
		data, _ := json.Marshal([]any{s, merchants, p.campaignNames})
		p.versions[id] = hashText(string(data))[:16]
	}
}

/*
vendorProfile
@Description 将商家注册表转换为采集、核验和展示共用的只读资料。
@Create OpenCode 2026-12-13
@Param v model.Vendor SQLite 商家记录
@Return merchant Merchant 商家资料
*/
func vendorProfile(v model.Vendor) Merchant {
	return Merchant{ID: v.ID, Name: v.Name, Hosts: append([]string{v.Host}, v.Hosts...), Aliases: v.Aliases,
		ForumAccounts: v.ForumAccounts, Affiliate: v.Affiliate, ProductParams: v.ProductParams,
		PublicParams: v.PublicParams, PreviousIDs: v.PreviousIDs}
}

/*
autoID
@Description 按注册域归并商家，兼容历史自动商家前缀和后台标识长度限制。
@Create OpenCode 2026-12-13
@Param host string 合法主机名
@Return id string 注册表主键
*/
func autoID(host string) string {
	key := model.SiteRoot(host)
	if len(key) > 155 {
		key = hashText(key)
	}
	return "auto:" + key
}

/*
normalizeVendors
@Description 将历史子域自动 ID 迁到注册域，沿用原活动键、价格历史和后台设置。
@Create OpenCode 2026-12-15
@Param ctx context.Context 启动上下文
@Return err error 迁移失败原因
*/
func (p *Pipeline) normalizeVendors(ctx context.Context) error {
	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]model.Vendor, len(rows))
	for _, v := range rows {
		byID[v.ID] = v
	}
	for _, old := range rows {
		id := autoID(old.Host)
		if !strings.HasPrefix(old.ID, "auto:") || id == old.ID {
			continue
		}
		v, exists := byID[id]
		if !exists {
			v = old
			v.ID = id
			v.PreviousIDs = append(v.PreviousIDs, old.ID)
		} else if err := mergeVendor(&v, old); err != nil {
			// 两份不同的人工配置不能静默覆盖，保留精确主机归属供管理员选择。
			continue
		}
		if err := p.store.SaveVendor(ctx, 0, "merge", v, old.ID); err != nil {
			return err
		}
		byID[id] = v
	}
	return nil
}

/*
restoreLegacyVendors
@Description 启动时只用旧报价的唯一购买域名补关联，不猜测同名商家，也不把购买入口升级为官网。
@Create OpenCode 2026-12-14
@Param ctx context.Context 启动上下文
@Return err error 查询或迁移失败原因
*/
func (p *Pipeline) restoreLegacyVendors(ctx context.Context) error {
	offers, err := p.store.LegacyOffers(ctx)
	if err != nil || len(offers) == 0 {
		return err
	}
	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	// 主域名、管理员确认的附加域名以及来源绑定均已有归属，不能重复创建。
	owners := map[string]string{}
	vendors := map[string]model.Vendor{}
	for _, v := range rows {
		vendors[v.ID] = v
		for _, h := range vendorProfile(v).Hosts {
			owners[h] = v.ID
		}
	}
	for host, m := range p.merchantHost {
		owners[host] = m.ID
	}
	// 短链、社区平台、同名多站及多个名称共用同一站点均不能证明唯一商家身份。
	blocked := map[string]bool{}
	for _, s := range p.feeds {
		if s.Merchant == "" {
			for _, host := range s.allowedHosts() {
				blocked[host] = true
			}
		}
	}
	candidates := map[string]model.Vendor{}
	names := map[string]string{}
	ambiguous := map[string]bool{}
	for _, o := range offers {
		old := o.MerchantID
		u, ok := publicURL(o.Terms.PurchaseURL)
		if !ok || old != labelKey(o.Merchant) || old == "" || blocked[u.Hostname()] || sharedHost(u.Hostname()) {
			ambiguous[old] = true
			continue
		}
		host := u.Hostname()
		id := firstText(owners[host], p.byRoot[model.SiteRoot(host)].ID)
		if id == "" {
			id = autoID(host)
		}
		v := vendors[id]
		if v.ID == "" {
			v = model.Vendor{ID: id, Host: host, Name: o.Merchant}
		} else if v.Disabled || !sameSite(vendorProfile(v).Hosts, host) ||
			(labelKey(v.Name) != old && !slices.ContainsFunc(v.Aliases, func(alias string) bool { return labelKey(alias) == old })) {
			ambiguous[old] = true
			continue
		}
		if prev := candidates[old]; prev.ID != "" && prev.ID != id {
			ambiguous[old] = true
		}
		if other := names[id]; other != "" && other != old {
			ambiguous[old], ambiguous[other] = true, true
		}
		names[id], candidates[old] = old, v
	}
	// 沿用合并事务重写商家引用和价格比较键，不重新发布活动或改变原始业务键。
	changed := false
	for old, v := range candidates {
		if ambiguous[old] {
			continue
		}
		if !slices.Contains(v.PreviousIDs, old) {
			v.PreviousIDs = append(v.PreviousIDs, old)
		}
		if err := p.store.SaveVendor(ctx, 0, "backfill", v, old); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	rows, err = p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	p.registry, _, err = sourceRegistry(p.sources, rows)
	return err
}

/*
importLegacy
@Description 将旧清单转成来源与商家绑定，已确认的档案和停用状态优先。
@Create OpenCode 2026-12-14
@Param vendors map[string]model.Vendor 本次导入的商家副本
@Param owners map[string]string 已登记域名的归属
@Return err error 主域或附加域名冲突
*/
func (s *Settings) importLegacy(vendors map[string]model.Vendor, owners map[string]string) error {
	for _, m := range s.Merchants {
		v := vendors[m.ID]
		if v.Host != "" && v.Host != m.Hosts[0] {
			return &common.InvalidParamError{Message: "商家主域名冲突: " + m.ID}
		}
		for _, host := range m.Hosts {
			if owner := owners[host]; owner != "" && owner != m.ID {
				return &common.InvalidParamError{Message: "商家域名冲突: " + host}
			}
			if !v.Managed {
				owners[host] = m.ID
			}
		}
		if !v.Managed {
			v.ID, v.Host, v.Name, v.Manual, v.Managed = m.ID, m.Hosts[0], m.Name, true, true
			v.Hosts, v.Aliases, v.ForumAccounts = m.Hosts[1:], m.Aliases, m.ForumAccounts
			v.Affiliate, v.ProductParams, v.PublicParams = m.Affiliate, m.ProductParams, m.PublicParams
			vendors[m.ID] = v
		}
	}
	s.Sources = slices.Clone(s.Sources)
	for i, src := range s.Sources {
		if src.Merchant != "" {
			s.Sources[i].OfficialHost, s.Sources[i].Merchant = vendors[src.Merchant].Host, ""
		}
	}
	s.Merchants = nil
	return nil
}

/*
sourceRegistry
@Description 按已确认的入口主机绑定商家。社区源不能批量声明外链为官网。
@Create OpenCode 2026-12-13
@Param raw Settings 已校验的来源配置，旧清单在绑定前转换
@Param rows []model.Vendor 现有商家
@Return runtime *registry 已解析的只读配置
@Return update store.RegistryUpdate 待提交的商家及绑定关系
@Return err error 域名归属冲突
*/
func sourceRegistry(raw Settings, rows []model.Vendor) (runtime *registry, update store.RegistryUpdate, err error) {
	byID := map[string]model.Vendor{}
	update.Owners = map[string]string{}
	bind := func(id string, hosts []string) {
		for _, host := range hosts {
			if owner := update.Owners[host]; owner != "" && owner != id {
				err = &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 已登记给 %s", host, owner)}
				return
			}
			update.Owners[host] = id
		}
	}
	for _, v := range rows {
		v.Sources = nil
		byID[v.ID] = v
		bind(v.ID, vendorProfile(v).Hosts)
	}
	// 只在导入旧清单时补齐档案，复用同一份域名归属索引检查冲突。
	if err == nil && raw.Merchants != nil {
		err = raw.importLegacy(byID, update.Owners)
	}
	if err != nil {
		return
	}
	runtime = &registry{sources: raw, feeds: slices.Clone(raw.Sources)}
	// 历史人工 ID 保持稳定，子域来源复用同一个商家。
	roots := map[string]string{}
	for host, id := range update.Owners {
		root := model.SiteRoot(host)
		if roots[root] == "" || id < roots[root] {
			roots[root] = id
		}
	}
	// page 默认就是管理员指定的官网。邮件使用已认证的发件域；共享渠道须显式确认归属。
	for i, src := range raw.Sources {
		// 旧视图仅用于导入导出，不参与实际采集、游标重置和工具授权。
		runtime.feeds[i].Views = nil
		runtime.feeds[i].Browser, runtime.feeds[i].Cart = false, false
		if src.Kind == "rss" || src.Kind == "forum" {
			runtime.feeds[i].Kind = "rss"
			runtime.feeds[i].Categories = nil
			runtime.feeds[i].ItemSelector, runtime.feeds[i].ContentSelector, runtime.feeds[i].IndexURL = "", "", ""
		}
		host := src.OfficialHost
		if host == "" && src.Kind == "page" {
			u, _ := publicURL(src.URL)
			host = u.Hostname()
		} else if host == "" && src.Kind == "email" {
			_, host, _ = strings.Cut(src.Senders[0], "@")
		}
		if host == "" {
			continue
		}
		root := model.SiteRoot(host)
		id := firstText(update.Owners[host], roots[root])
		if id == "" {
			id = autoID(host)
		}
		roots[root] = id
		v := byID[id]
		if v.ID == "" {
			v = model.Vendor{ID: id, Host: host, Name: src.Name}
		} else if update.Owners[host] == "" && !sameSite(vendorProfile(v).Hosts, host) {
			err = &common.InvalidParamError{Message: "商家 ID 冲突: " + id}
			return
		}
		v.Sources = append(v.Sources, src.ID)
		byID[id] = v
		runtime.feeds[i].Merchant = id
		bind(id, []string{host})
		if src.Kind != "telegram" {
			bind(id, src.allowedHosts())
		}
	}
	if err != nil {
		return
	}
	// 运行时按稳定顺序生成任务版本，后台修改会让旧任务失效，普通 AI 发现不会。
	extra := map[string][]string{}
	for host, id := range update.Owners {
		extra[id] = append(extra[id], host)
	}
	runtime.legacyIDs = map[string][]string{}
	var merchants []Merchant
	for _, v := range byID {
		if !v.Manual && len(v.Sources) == 0 {
			if len(v.PreviousIDs) > 0 {
				runtime.legacyIDs[v.ID] = v.PreviousIDs
			}
			continue
		}
		update.Vendors = append(update.Vendors, v)
		m := vendorProfile(v)
		for _, host := range extra[v.ID] {
			if !slices.Contains(m.Hosts, host) {
				m.Hosts = append(m.Hosts, host)
			}
		}
		slices.Sort(m.Hosts[1:])
		merchants = append(merchants, m)
	}
	slices.SortFunc(merchants, func(a, b Merchant) int { return strings.Compare(a.ID, b.ID) })
	runtime.index(merchants)
	return
}

/*
jobContext
@Description 把采集、上新和复查组批绑定到当前配置；远端任务另由 syncOne 校验版本。
@Create OpenCode 2026-12-12 20:11:26
@Param parent context.Context 上层任务上下文
@Return ctx context.Context 绑定当前配置版本的任务上下文
@Return done func() 调用者必须延迟执行的释放函数
*/
func (p *Pipeline) jobContext(parent context.Context) (context.Context, func()) {
	// 上层超时和配置切换都能中断本轮。调用方须先结束所有读取索引的子任务，再执行 done。
	p.configMu.RLock()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(p.jobs, cancel)
	return ctx, func() {
		stop()
		cancel()
		p.configMu.RUnlock()
	}
}

/*
ImportSources
@Description 先校验整份文件，再串行切换配置。写入失败时旧索引和旧库仍可继续使用。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param raw []byte 上传的清单字节
@Return err error 失败原因，成功为 nil
*/
func ImportSources(ctx context.Context, actor int64, raw []byte) error {
	if scheduled == nil {
		return ErrStoreUnavailable
	}
	settings, err := ParseSettings(raw)
	if err != nil {
		return &common.InvalidParamError{Message: err.Error()}
	}
	return scheduled.replaceSettings(ctx, actor, settings)
}

/*
replaceSettings
@Description 中止本地采集和组批，识别需重采的来源；事务提交后再替换内存索引。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param settings Settings 完整来源及商家配置
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) replaceSettings(ctx context.Context, actor int64, settings Settings) error {
	// 串行比较和替换，完全相同的清单直接返回，不中断采集，也不重复写审计。
	p.importMu.Lock()
	defer p.importMu.Unlock()
	if p.registry != nil && settings.Merchants == nil && reflect.DeepEqual(settings, p.sources) {
		return nil
	}
	// 先发取消信号再等读锁释放；即使事务回滚，后续任务也要有可用的上下文。
	p.stopJobs()
	p.configMu.Lock()
	defer p.configMu.Unlock()
	p.jobs, p.stopJobs = context.WithCancel(context.Background())

	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	runtime, update, err := sourceRegistry(settings, rows)
	if err != nil {
		return err
	}
	content, err := json.Marshal(runtime.sources)
	if err != nil {
		return err
	}
	update.Content, update.SourceCount = string(content), len(runtime.feeds)
	// 从旧来源出发找删除和变更项。新增来源没有旧进度需要清理。
	if p.registry != nil {
		for _, old := range p.feeds {
			// 名称和频率变化不影响候选内容，也不应触发邮箱重新收信。
			s := runtime.sourceByID[old.ID]
			old.Interval, old.Name = s.Interval, s.Name
			// 工作流只影响尚未处理的帖子，不要求重新采集。
			if old.Kind == "rss" {
				old.Workflow = s.Workflow
			}
			if !reflect.DeepEqual(old, s) {
				update.Reset = append(update.Reset, old.ID)
			}
		}
	}
	// 事务失败仍使用旧索引；提交后在同一把写锁下切换，读者不会看到新旧混用的配置。
	if err = p.store.ReplaceRegistry(ctx, actor, update); err != nil {
		return err
	}
	p.registry = runtime
	return nil
}

/*
ExportSources
@Description 只导出可再次上传的人工配置，不导出动态商家、任务状态或环境变量。
@Create OpenCode 2026-12-12 20:11:26
@Return settings Settings 仅含来源的清单
@Return err error 失败原因，成功为 nil
*/
func ExportSources() (Settings, error) {
	p := scheduled
	if p == nil {
		return Settings{}, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	return p.sources, nil
}
