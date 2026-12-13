package service

import (
	"context"
	"encoding/json"
	"reflect"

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
	settings := Settings{Sources: []Source{}, Merchants: []Merchant{}}
	p.reasoningEffort = row.ReasoningEffort
	if row.Content != "" {
		settings, err = ParseSettings([]byte(row.Content))
		if err != nil {
			return err
		}
	}
	p.indexSettings(settings)
	p.jobs, p.stopJobs = context.WithCancel(ctx)
	if initial.Sources == nil && initial.Merchants == nil {
		return nil
	}
	if initial.Sources == nil {
		initial.Sources = []Source{}
	}
	if initial.Merchants == nil {
		initial.Merchants = []Merchant{}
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
	p.settings = settings
	p.sourceByID = make(map[string]Source, len(settings.Sources))
	p.sourceByID[manualReview] = Source{ID: manualReview, Kind: "manual"}
	p.campaignNames = make(map[string]string)
	p.merchantByID = make(map[string]Merchant, len(settings.Merchants))
	p.merchantHost = make(map[string]Merchant)
	for _, s := range settings.Sources {
		p.sourceByID[s.ID] = s
		if s.CampaignName != "" {
			p.campaignNames[canonicalURL(s.URL)] = s.CampaignName
		}
	}
	for _, m := range settings.Merchants {
		p.merchantByID[m.ID] = m
		for _, host := range m.Hosts {
			p.merchantHost[host] = m
		}
	}
}

/*
jobContext
@Description 让一次采集、上新或复查始终使用同一份配置。导入时取消旧任务，避免等待模型超时。
@Create OpenCode 2026-12-12 20:11:26
@Param parent context.Context 上层任务上下文
@Return ctx context.Context 绑定当前配置版本的任务上下文
@Return done func() 调用者必须延迟执行的释放函数
*/
func (p *Pipeline) jobContext(parent context.Context) (context.Context, func()) {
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
@Description 中止旧版任务，识别需重采的来源；事务提交后再替换内存索引。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param settings Settings 完整来源及商家配置
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) replaceSettings(ctx context.Context, actor int64, settings Settings) error {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	if reflect.DeepEqual(settings, p.settings) {
		return nil
	}
	// 先发取消信号再等读锁释放；即使事务回滚，后续任务也要有可用的上下文。
	p.stopJobs()
	p.configMu.Lock()
	defer p.configMu.Unlock()
	p.jobs, p.stopJobs = context.WithCancel(context.Background())

	content, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	update := store.RegistryUpdate{Content: string(content), SourceCount: len(settings.Sources), Owners: make(map[string]string)}
	for _, m := range settings.Merchants {
		update.Vendors = append(update.Vendors, model.Vendor{ID: m.ID, Name: m.Name, Host: m.Hosts[0], Manual: true})
		for _, host := range m.Hosts {
			update.Owners[host] = m.ID
		}
	}
	next := make(map[string]Source, len(settings.Sources))
	for _, s := range settings.Sources {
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
	if err = p.store.ReplaceRegistry(ctx, actor, update); err != nil {
		return err
	}
	p.indexSettings(settings)
	return nil
}

/*
ExportSources
@Description 只导出可再次上传的人工配置，不导出动态商家、任务状态或环境变量。
@Create OpenCode 2026-12-12 20:11:26
@Return settings Settings 商家和来源配置
@Return err error 失败原因，成功为 nil
*/
func ExportSources() (Settings, error) {
	p := scheduled
	if p == nil {
		return Settings{}, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	return p.settings, nil
}
