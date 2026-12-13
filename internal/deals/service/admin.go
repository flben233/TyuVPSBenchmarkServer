package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/response"
)

/*
AdminOverview
@Description 合并来源配置、运行状态与活动证据，游标和内部访问路径不进入公开接口。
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
	statuses := map[string]model.SourceProgress{}
	for _, v := range data.Sources {
		v.Cursor = ""
		statuses[v.SourceID] = v
	}
	sources := make([]response.SourceStatus, 0, len(p.settings.Sources))
	for _, s := range p.settings.Sources {
		encoded, _ := json.Marshal(s)
		sources = append(sources, response.SourceStatus{
			ID: s.ID, Name: s.Name, Version: hashText(string(encoded))[:8], Pending: data.Pending[s.ID], State: statuses[s.ID],
		})
	}
	details, err := p.details(ctx, data.Campaigns)
	paths := map[uint][][]string{}
	for _, d := range details {
		for _, e := range d.Sources {
			if len(e.Path) > 0 {
				paths[d.ID] = append(paths[d.ID], append(e.Path, e.URL))
			}
		}
	}
	return &response.AdminOverview{
		ReasoningEffort: firstText(p.reasoningEffort, "default"),
		Enabled:         p.enabled, Campaigns: data.Campaigns, Details: details, Merchants: data.Merchants,
		Sources: sources, Audit: data.Audit, Paths: paths,
	}, err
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
	if r.Action == "reasoning" {
		p.configMu.Lock()
		defer p.configMu.Unlock()
		if err := p.store.Manage(ctx, actor, r); err != nil {
			return err
		}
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
		return p.store.CancelTask(ctx, r.Key, actor)
	case "retry":
		t, err := p.store.Task(ctx, r.Key)
		if err != nil || t.Finished == nil || len(t.Payload) == 0 || !p.taskAllowed(ctx, p.store, t) {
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
				c, err := p.store.Campaign(ctx, item.ID)
				if err != nil {
					return err
				}
				if c.ID == 0 || c.Terminal() || strconv.Itoa(int(c.Revision)) != item.Version {
					continue
				}
			} else {
				c, err := p.store.GetCandidate(ctx, item.ID)
				if err != nil {
					return err
				}
				if c.Hash != item.Version || c.ProcessedHash == c.Hash {
					continue
				}
			}
			remaining = append(remaining, item)
		}
		if len(remaining) == 0 {
			return errors.New("task already processed")
		}
		batch.Items = remaining
		batch.AsOf = time.Now().UTC()
		return p.enqueue(ctx, batch, t.Merchant, t.ID, actor)
	case "source", "collect":
		if _, ok := p.sourceByID[r.Key]; !ok || r.Key == manualReview {
			return errors.New("unknown source")
		}
	case "register":
		r.Key = labelKey(r.Merchant)
		if r.Key == "" || !validHost(r.Host) || p.merchantHost[r.Host].ID != "" {
			return errors.New("invalid merchant")
		}
	case "create", "edit":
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
	if resp.StatusCode/100 == 2 {
		if state.Problem == "" {
			state.LastAlert = nil
		} else {
			state.LastAlert = &now
		}
	}
}
