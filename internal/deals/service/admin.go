package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/response"
)

/*
AdminOverview
@Description 合并来源配置、运行状态和商家统计，不加载活动明细和证据。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Return overview *response.AdminOverview 管理页面数据
@Return err error 失败原因，成功为 nil
@Modify description 返回调度开关和完整来源配置的版本指纹。
*/
func AdminOverview(ctx context.Context) (*response.AdminOverview, error) {
	p := scheduled
	if p == nil {
		return nil, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	data, err := p.store.Overview(ctx)
	if err != nil {
		return nil, err
	}
	// 持久化进度可能包含已删除来源和内部监控项。按当前清单重新关联，并移除邮箱等增量游标。
	statuses := map[string]model.SourceProgress{}
	for _, v := range data.Sources {
		v.Cursor = ""
		statuses[v.SourceID] = v
	}
	// 管理页展示单个来源的短指纹；任务发布权另用包含商家与专页映射的版本。
	sources := make([]response.SourceStatus, 0, len(p.feeds))
	for _, s := range p.feeds {
		encoded, _ := json.Marshal(s)
		sources = append(sources, response.SourceStatus{
			ID: s.ID, Name: s.Name, Version: hashText(string(encoded))[:8], Pending: data.Pending[s.ID], State: statuses[s.ID],
		})
	}
	return &response.AdminOverview{
		ReasoningEffort: firstText(p.reasoningEffort, "default"),
		Enabled:         p.enabled, Merchants: data.Merchants, Sources: sources, Audit: data.Audit,
	}, nil
}

/*
AdminCampaigns
@Description 分页读取活动摘要，不加载证据与价格历史。
@Create OpenCode 2026-12-14
@Param ctx context.Context 请求上下文
@Param f request.AdminFilter 筛选条件
@Return rows []model.Campaign 活动摘要
@Return total int64 活动总数
@Return err error 查询错误
*/
func AdminCampaigns(ctx context.Context, f request.AdminFilter) ([]model.Campaign, int64, error) {
	if scheduled == nil {
		return nil, 0, ErrStoreUnavailable
	}
	f.Keyword = strings.TrimSpace(f.Keyword)
	return scheduled.store.AdminCampaigns(ctx, f)
}

/*
AdminDetail
@Description 按活动复用公开详情组装，再附上仅管理员可见的访问路径。
@Create OpenCode 2026-12-14
@Param ctx context.Context 请求上下文
@Param id string 活动编号
@Return detail *response.AdminDetail 活动不存在时为空
@Return err error 查询错误
*/
func AdminDetail(ctx context.Context, id string) (*response.AdminDetail, error) {
	p := scheduled
	if p == nil {
		return nil, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	c, err := p.store.Campaign(ctx, id)
	if err != nil || c.ID == 0 {
		return nil, err
	}
	rows, err := p.details(ctx, []model.Campaign{c})
	if err != nil {
		return nil, err
	}
	d := &response.AdminDetail{Deal: rows[0]}
	for _, e := range d.Sources {
		if len(e.Path) > 0 {
			d.Paths = append(d.Paths, append(e.Path, e.URL))
		}
	}
	return d, nil
}

/*
Manage
@Description 根据操作类型验证目标、商家及公开链接，交由存储层执行。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param r request.Manage 管理动作及目标参数
@Return err error 失败原因，成功为 nil
@Modify description 操作期间固定配置版本，避免目标在校验后被替换。
@Modify description 支持取消任务及按最新业务版本重试失败条目。
*/
func Manage(ctx context.Context, actor int64, r request.Manage) error {
	p := scheduled
	if p == nil {
		return ErrStoreUnavailable
	}
	switch r.Action {
	case "profile", "merge", "register", "promote":
		return p.manageVendor(ctx, actor, r)
	}
	if r.Action == "reasoning" {
		// 先提交数据库再切换内存设置。只影响后续入队和人工重试，已投递任务沿用原请求。
		p.configMu.Lock()
		defer p.configMu.Unlock()
		if err := p.store.Manage(ctx, actor, r); err != nil {
			return err
		}
		// 默认值在请求里省略，让 Python 读取部署环境或模型提供商的默认配置。
		p.reasoningEffort = r.Key
		if r.Key == "default" {
			p.reasoningEffort = ""
		}
		return nil
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	r.Title = strings.TrimSpace(r.Title)
	switch r.Action {
	case "cancel":
		// 这里只登记取消意图，远端通知和释放占用由对账入口统一处理。
		return p.store.CancelTask(ctx, r.Key, actor)
	case "retry":
		// 只允许对已完成、仍有失败输入且配置授权未变化的任务发起重试。
		t, err := p.store.Task(ctx, r.Key)
		if err != nil || t.Finished == nil || len(t.Payload) == 0 {
			return errors.New("no retryable task")
		}
		if allowed, err := p.taskAllowed(ctx, p.store, t); err != nil || !allowed {
			return errors.New("no retryable task")
		}
		var batch agentBatch
		if err = json.Unmarshal(t.Payload, &batch); err != nil {
			return err
		}
		// 失败项可能已由下一轮调度处理，重试前再次核对当前版本。
		remaining := batch.Items[:0]
		for _, item := range batch.Items {
			if t.Kind == "review" {
				// 活动可能已经被人工修改、到期或补货，不能拿旧套餐快照重新检查。
				c, err := p.store.Campaign(ctx, item.ID)
				if err != nil {
					return err
				}
				if !item.currentCampaign(c, t.Merchant) {
					continue
				}
			} else {
				// 候选正文变化或已发布时跳过，避免从任务历史重新消费过时内容。
				c, err := p.store.GetCandidate(ctx, item.ID)
				if err != nil {
					return err
				}
				if !item.currentCandidate(c, t.Source) {
					continue
				}
			}
			remaining = append(remaining, item)
		}
		if len(remaining) == 0 {
			return errors.New("task already processed")
		}
		// 生成新任务并重新申请占用，保留原任务 ID 作为 Parent；核验时间取本次操作时间。
		batch.Items = remaining
		batch.AsOf = time.Now().UTC()
		return p.enqueue(ctx, batch, t.Merchant, t.ID, actor)
	case "source", "collect":
		// 人工活动专用的内部来源没有轮询入口，不能作为普通来源操作。
		if _, ok := p.sourceByID[r.Key]; !ok || r.Key == manualReview {
			return errors.New("unknown source")
		}
		// 来源停用期间无活动的自动商家可能已回收，重新启用时恢复同一个身份和来源关联。
		if s := p.sourceByID[r.Key]; r.Action == "source" && !r.Disabled && s.Merchant != "" {
			m := p.merchantByID[s.Merchant]
			v := model.Vendor{ID: m.ID, Name: m.Name, Host: m.Hosts[0]}
			for _, src := range p.feeds {
				if src.Merchant == m.ID {
					v.Sources = append(v.Sources, src.ID)
				}
			}
			return p.store.EnableSource(ctx, actor, r, v)
		}
	case "create", "edit":
		// 标题是活动展示与后续核验依据；人工提供的地址也必须满足公开地址格式。
		if r.Title == "" {
			return errors.New("empty title")
		}
		if _, ok := publicURL(r.URL); r.URL != "" && !ok {
			return errors.New("invalid URL")
		}
	}
	return p.store.Manage(ctx, actor, r)
}

/*
manageVendor
@Description 在切换索引前校验商家身份、域名冲突与推广配置，合并时保留旧活动键。
@Create OpenCode 2026-12-13
@Param ctx context.Context 操作上下文
@Param actor int64 管理员 ID
@Param r request.Manage 商家操作
@Return err error 校验或写入错误
*/
func (p *Pipeline) manageVendor(ctx context.Context, actor int64, r request.Manage) error {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	p.configMu.Lock()
	defer p.configMu.Unlock()
	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	// 辅助域名与主域名使用相同的唯一归属约束。
	if r.Action == "register" {
		r.Host = strings.ToLower(strings.TrimSpace(r.Host))
		r.Key = autoID(r.Host)
		if !validHost(r.Host) || slices.ContainsFunc(rows, func(v model.Vendor) bool { return v.ID == r.Key || sameSite(vendorProfile(v).Hosts, r.Host) }) {
			return errors.New("invalid merchant")
		}
		rows = append(rows, model.Vendor{ID: r.Key, Name: r.Merchant, Host: r.Host})
	}
	i := slices.IndexFunc(rows, func(v model.Vendor) bool { return v.ID == r.Key })
	if i < 0 {
		return errors.New("unknown merchant")
	}
	v := rows[i]
	from := ""
	switch r.Action {
	case "profile":
		// 主域名保持稳定。编辑器提交完整资料，允许清空别名、附加域和 AFF。
		v.Name, v.Hosts, v.Aliases = strings.TrimSpace(r.Merchant), r.Hosts, r.Aliases
		v.Affiliate, v.ForumAccounts = r.Affiliate, r.ForumAccounts
		v.ProductParams, v.PublicParams = r.ProductParams, r.PublicParams
	case "merge":
		j := slices.IndexFunc(rows, func(other model.Vendor) bool { return other.ID == r.Target })
		if j < 0 || j == i || v.Disabled || rows[j].Disabled {
			return errors.New("invalid merge target")
		}
		// 冲突的推广规则必须先由管理员取舍，不自动覆盖。
		old := v
		v, from = rows[j], old.ID
		if err := mergeVendor(&v, old); err != nil {
			return err
		}
		rows = slices.Delete(rows, i, i+1)
		i = slices.IndexFunc(rows, func(row model.Vendor) bool { return row.ID == v.ID })
	}
	// 只有管理员明确确认的资料进入官方索引；来源授权不反写成人工域名。
	v.Manual, v.Managed = true, true
	v.Discovered = slices.DeleteFunc(v.Discovered, func(h string) bool { return h == v.Host || slices.Contains(v.Hosts, h) })
	rows[i] = v
	if err := vendorProfile(v).validate(); err != nil {
		return err
	}
	runtime, update, err := sourceRegistry(p.sources, rows)
	if err != nil {
		return err
	}
	for _, row := range update.Vendors {
		if row.ID == v.ID {
			v.Sources = row.Sources
		}
	}
	if err := p.store.SaveVendor(ctx, actor, r.Action, v, from); err != nil {
		return err
	}
	p.registry = runtime
	return nil
}

/*
mergeVendor
@Description 合并手动选择或域名迁移的商家资料，保留历史身份和禁用状态。
@Create OpenCode 2026-12-15
@Param v *model.Vendor 目标商家
@Param old model.Vendor 原商家
@Return err error 推广规则冲突
*/
func mergeVendor(v *model.Vendor, old model.Vendor) error {
	if old.Affiliate != nil {
		if v.Affiliate != nil && *v.Affiliate != *old.Affiliate {
			return errors.New("conflicting affiliate rules")
		}
		v.Affiliate = old.Affiliate
	}
	v.Manual, v.Managed, v.Disabled = v.Manual || old.Manual, v.Managed || old.Managed, v.Disabled || old.Disabled
	v.Sources = slices.Concat(v.Sources, old.Sources)
	v.PreviousIDs = slices.Concat(v.PreviousIDs, old.PreviousIDs, []string{old.ID})
	v.Hosts = slices.Concat(v.Hosts, vendorProfile(old).Hosts)
	v.Aliases = slices.Concat(v.Aliases, old.Aliases, []string{old.Name})
	v.Discovered = slices.Concat(v.Discovered, old.Discovered)
	v.ProductParams = slices.Concat(v.ProductParams, old.ProductParams)
	v.PublicParams = slices.Concat(v.PublicParams, old.PublicParams)
	if v.ForumAccounts == nil {
		v.ForumAccounts = map[string][]string{}
	}
	for forum, names := range old.ForumAccounts {
		v.ForumAccounts[forum] = append(v.ForumAccounts[forum], names...)
	}
	return nil
}

/*
AdminTasks
@Description 查询最近的任务及其执行时间线，不返回原始输入。
@Create OpenCode 2026-12-12
@Param ctx context.Context 请求上下文
@Return tasks []model.AgentTask 最近任务
@Return err error 查询失败原因
*/
func AdminTasks(ctx context.Context) ([]model.AgentTask, error) {
	if scheduled == nil {
		return nil, ErrStoreUnavailable
	}
	return scheduled.store.Tasks(ctx, false)
}

/*
MCPHealth
@Description 探测受信任配置的工具列表，不接受用户指定地址。
@Create OpenCode 2026-12-12
@Param ctx context.Context 请求上下文
@Return status map[string]string 两个 MCP 的可用状态
@Return err error 任务服务不可达
*/
func MCPHealth(ctx context.Context) (map[string]string, error) {
	if scheduled == nil || !scheduled.enabled {
		return nil, ErrStoreUnavailable
	}
	// MCP 连接配置与密钥只由 Python 持有，Go 仅转交服务端返回的健康分类。
	var status map[string]string
	_, err := scheduled.tasks.taskRequest(ctx, "GET", "/mcp-health", nil, &status)
	return status, err
}

/*
alert
@Description 合并连续故障，冷却期内不重复通知，恢复后清除告警标记。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param state *model.SourceProgress 待更新的来源运行状态
@Param now time.Time 本轮处理时间
*/
func (p *Pipeline) alert(ctx context.Context, state *model.SourceProgress, now time.Time) {
	urls := os.Getenv("DEALS_NOTIFY_URL")
	if urls == "" || config.Get().AppriseURL == "" {
		return
	}
	// 连续异常按来源冷却，只有曾经发出告警才发送恢复通知。
	msg := ""
	if state.Problem != "" && (state.LastAlert == nil || now.Sub(*state.LastAlert) > 6*time.Hour) {
		msg = state.Problem
	}
	if state.Problem == "" && state.Failures == 0 && state.LastAlert != nil {
		msg = "采集已恢复"
	}
	if msg == "" {
		return
	}
	// 只发送来源标识和问题摘要，不能把原始邮件、模型响应或内部请求头带入通知。
	b, _ := json.Marshal(map[string]string{"urls": urls, "title": "Lolicon Deals", "body": state.SourceID + ": " + msg})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, config.Get().AppriseURL, bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
	// 投递成功才推进冷却时间，发送失败时保留原状态等下一轮重试。
	if resp.StatusCode/100 == 2 {
		if state.Problem == "" {
			state.LastAlert = nil
		} else {
			state.LastAlert = &now
		}
	}
}
