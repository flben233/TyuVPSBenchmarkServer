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
		clean, runtime, _, err := sourceRegistry(settings, rows)
		if err != nil {
			return err
		}
		p.sources = clean
		p.indexSettings(runtime)
	}
	// 两个 nil 表示沿用数据库；显式空数组表示要求清空。不要在判断前把 nil 归一化。
	if initial.Sources == nil && initial.Merchants == nil {
		return nil
	}
	if initial.Sources == nil {
		initial.Sources = []Source{}
	}
	return p.replaceSettings(ctx, 0, initial)
}

// 带空格的内部标识不会与导入的来源 ID 冲突。人工录入的活动仅访问已登记商家的公开链接。
const manualReview = "manual review"

/*
indexSettings
@Description 构建只读查找表。运行时仅在持有配置写锁且数据库提交成功后调用。
@Create OpenCode 2026-12-12 20:11:26
@Param settings Settings 完整来源及商家配置
@Modify description 建立官网单活动专页的名称索引。
*/
func (p *Pipeline) indexSettings(settings Settings) {
	// 运行时合并数据库中的人工资料和来源授权，剥离其他自动发现的未确认域名。
	p.settings = settings
	p.sourceByID = make(map[string]Source, len(settings.Sources))
	p.sourceByID[manualReview] = Source{ID: manualReview, Kind: "manual"}
	p.campaignNames = make(map[string]string)
	p.merchantByID = make(map[string]Merchant, len(settings.Merchants))
	p.merchantHost = make(map[string]Merchant)
	// 专页名称按规范化 URL 共享，社区帖跟进同一官网时也能归并到同一活动。
	for _, s := range settings.Sources {
		p.sourceByID[s.ID] = s
		if s.CampaignName != "" {
			p.campaignNames[canonicalURL(s.URL)] = s.CampaignName
		}
	}
	// 所有确认的域名均可归属官网；仅见于外链的主机不进入这个索引。
	for _, m := range settings.Merchants {
		p.merchantByID[m.ID] = m
		for _, host := range m.Hosts {
			p.merchantHost[host] = m
		}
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
@Description 自动商家按主机稳定归并，兼容历史 www 键及后台标识长度限制。
@Create OpenCode 2026-12-13
@Param host string 合法主机名
@Return id string 注册表主键
*/
func autoID(host string) string {
	key := strings.TrimPrefix(host, "www.")
	if len(key) > 155 {
		key = hashText(key)
	}
	return "auto:" + key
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
	for _, s := range p.settings.Sources {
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
		id := owners[host]
		if id == "" {
			id = autoID(host)
		}
		v := vendors[id]
		if v.ID == "" {
			v = model.Vendor{ID: id, Host: host, Name: o.Merchant}
		} else if v.Disabled || (owners[host] == "" && autoID(v.Host) != id) ||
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
	_, runtime, _, err := sourceRegistry(p.sources, rows)
	if err == nil {
		p.indexSettings(runtime)
	}
	return err
}

/*
sourceRegistry
@Description 将旧清单转换为纯来源配置，按已确认的入口主机绑定商家。社区源不能批量声明外链为官网。
@Create OpenCode 2026-12-13
@Param raw Settings 新旧格式清单
@Param rows []model.Vendor 现有商家
@Return clean Settings 可导出的配置
@Return runtime Settings 已解析的运行时配置
@Return update store.RegistryUpdate 待提交的商家及绑定关系
@Return err error 域名归属冲突
*/
func sourceRegistry(raw Settings, rows []model.Vendor) (clean, runtime Settings, update store.RegistryUpdate, err error) {
	clean.Sources = slices.Clone(raw.Sources)
	runtime.Sources = slices.Clone(raw.Sources)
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
	}
	// 兼容旧备份；后台改过的资料和停用状态优先于旧文件。
	for _, m := range raw.Merchants {
		v := byID[m.ID]
		if v.Host != "" && v.Host != m.Hosts[0] {
			err = &common.InvalidParamError{Message: "商家主域名冲突: " + m.ID}
			return
		}
		if !v.Managed {
			v.ID, v.Name, v.Host, v.Manual, v.Managed = m.ID, m.Name, m.Hosts[0], true, true
			v.Hosts, v.Aliases, v.ForumAccounts = m.Hosts[1:], m.Aliases, m.ForumAccounts
			v.Affiliate, v.ProductParams, v.PublicParams = m.Affiliate, m.ProductParams, m.PublicParams
			byID[v.ID] = v
		}
	}
	for _, v := range byID {
		bind(v.ID, vendorProfile(v).Hosts)
	}
	// 已迁移的旧清单即使不能覆盖后台资料，也不能声明其他商家的域名。
	for _, m := range raw.Merchants {
		for _, h := range m.Hosts {
			if owner := update.Owners[h]; owner != "" && owner != m.ID {
				err = &common.InvalidParamError{Message: "商家域名冲突: " + h}
				return
			}
		}
	}
	// page 默认就是管理员指定的官网。邮件使用已认证的发件域；共享渠道须显式确认归属。
	for i, src := range raw.Sources {
		host := src.OfficialHost
		if src.Merchant != "" {
			host = byID[src.Merchant].Host
			clean.Sources[i].Merchant = ""
			clean.Sources[i].OfficialHost = host
		} else if host == "" && src.Kind == "page" {
			u, _ := publicURL(src.URL)
			host = u.Hostname()
		} else if host == "" && src.Kind == "email" {
			_, host, _ = strings.Cut(src.Senders[0], "@")
		}
		if host == "" {
			continue
		}
		id := update.Owners[host]
		if id == "" {
			id = autoID(host)
		}
		v := byID[id]
		if v.ID == "" {
			v = model.Vendor{ID: id, Host: host, Name: src.Name}
		} else if update.Owners[host] == "" && autoID(v.Host) != id {
			err = &common.InvalidParamError{Message: "商家 ID 冲突: " + id}
			return
		}
		v.Sources = append(v.Sources, src.ID)
		byID[id] = v
		runtime.Sources[i] = clean.Sources[i]
		runtime.Sources[i].Merchant = id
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
		runtime.Merchants = append(runtime.Merchants, m)
	}
	slices.SortFunc(runtime.Merchants, func(a, b Merchant) int { return strings.Compare(a.ID, b.ID) })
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
	if err := settings.validate(); err != nil {
		return err
	}
	if settings.Merchants == nil && reflect.DeepEqual(settings, p.sources) {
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
	clean, runtime, update, err := sourceRegistry(settings, rows)
	if err != nil {
		return err
	}
	content, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	update.Content, update.SourceCount = string(content), len(clean.Sources)
	// 从旧来源出发找删除和变更项。新增来源没有旧进度需要清理。
	next := make(map[string]Source, len(settings.Sources))
	for _, s := range runtime.Sources {
		next[s.ID] = s
	}
	for _, old := range p.settings.Sources {
		// 名称和频率变化不影响候选内容，也不应触发邮箱重新收信。
		s := next[old.ID]
		old.Interval, old.Name = s.Interval, s.Name
		if !reflect.DeepEqual(old, s) {
			update.Reset = append(update.Reset, old.ID)
		}
	}
	// 事务失败仍使用旧索引；提交后在同一把写锁下切换，读者不会看到新旧混用的配置。
	if err = p.store.ReplaceRegistry(ctx, actor, update); err != nil {
		return err
	}
	p.sources = clean
	p.indexSettings(runtime)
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
