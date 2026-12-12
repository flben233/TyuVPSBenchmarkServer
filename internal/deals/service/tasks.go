package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

// remoteStatus Python 返回的状态和增量事件。
type remoteStatus struct {
	ID        string             // 远端任务标识
	State     string             // 执行状态
	Started   *time.Time         // 开始时间
	Heartbeat *time.Time         // 独立心跳
	Progress  *time.Time         // 有效进展
	Error     string             // 脱敏错误
	Usage     model.AgentUsage   // 累计用量
	Events    []model.AgentEvent // 游标之后的事件
}

// decision 不直接信任模型的处理结论。
type decision struct {
	ID     string           `json:"item_id"` // 输入条目标识
	Status string           // 处理状态
	Offers []extractedOffer // 提取报价
	Review store.Review     // 复查结论
}

// visited 是执行器独立记录的实际访问结果。
type visited struct {
	model.Document      // 页面快照
	OptionID       uint `json:"option_id"` // 试券时的报价标识
}

// batchOutput 将模型回答和工具证据分开传输。
type batchOutput struct {
	Results   []decision // 逐项结论
	Documents []visited  // 工具实际访问的文档
}

/*
taskRequest
@Description 仅执行短请求，模型运行时间与 Go 请求超时解耦。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param method string 请求方法
@Param path string 内部任务路径
@Param body []byte 已序列化的请求
@Param out any 接收状态或结果
@Return code int HTTP 状态码
@Return err error 传输或解码错误
*/
func (e extractor) taskRequest(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	if e.token == "" {
		return 0, errModelUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.endpoint+"tasks"+path, bytes.NewReader(body))
	if err != nil {
		return 0, errModelUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, errModelUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out != nil {
		err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
	}
	return resp.StatusCode, err
}

/*
syncDeals
@Description 独立于采集周期定时对账，不依赖管理页在线。
@Create OpenCode 2026-12-12
*/
func syncDeals() {
	if scheduled == nil || !scheduled.enabled {
		return
	}
	if err := scheduled.SyncTasks(context.Background()); err != nil {
		log.Printf("deals tasks: %v", err)
	}
}

/*
monitorTasks
@Description 汇总队列及模型、MCP 异常，复用来源通知的冷却和恢复机制。
@Create OpenCode 2026-12-12
*/
func monitorTasks() {
	p := scheduled
	if p == nil || !p.enabled || os.Getenv("DEALS_NOTIFY_URL") == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tasks, err := p.store.Tasks(ctx, false)
	if err != nil {
		return
	}
	monitor, err := p.store.GetSourceProgress(ctx, "agent:queue")
	if err != nil {
		return
	}
	now := time.Now().UTC()
	monitor.Problem = ""
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.Finished == nil {
			if t.Heartbeat != nil && now.Sub(*t.Heartbeat) > 45*time.Second {
				monitor.Problem = t.Source + " 执行器心跳失联"
			} else if t.Started == nil && now.Sub(t.CreatedAt) > 5*time.Minute {
				monitor.Problem = t.Source + " 任务等待超过 5 分钟"
			}
		} else if !seen[t.Source] && now.Sub(*t.Finished) < 6*time.Hour {
			seen[t.Source] = true
			if t.State == "failed" || t.State == "timed_out" {
				monitor.Problem = t.Source + " Agent 任务失败 " + t.Error
			} else if t.State == "partial" && slices.ContainsFunc(t.Events, func(e model.AgentEvent) bool { return e.Step == "tool_failed" }) {
				monitor.Problem = t.Source + " MCP 工具异常，存在待重试项"
			}
		}
		if monitor.Problem != "" {
			break
		}
	}
	if limit, _ := strconv.Atoi(os.Getenv("DEALS_DAILY_TOKENS")); limit > 0 && p.store.OverBudget(ctx, limit) {
		monitor.Problem = "每日模型额度已用完"
	}
	if monitor.Problem == "" && monitor.LastAlert == nil {
		return
	}
	p.alert(ctx, &monitor, now)
	if err = p.store.SaveSourceProgress(ctx, monitor); err != nil {
		log.Printf("deals task alerts: %v", err)
	}
}

/*
SyncTasks
@Description 按原 ID 重投、轮询、落库并确认回收。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Return err error 对账异常
*/
func (p *Pipeline) SyncTasks(ctx context.Context) error {
	if !p.syncMu.TryLock() {
		return nil
	}
	defer p.syncMu.Unlock()
	tasks, err := p.store.Tasks(ctx, true)
	if err != nil {
		return err
	}
	errs := make(chan error, len(tasks))
	limit := make(chan struct{}, 4)
	for _, t := range tasks {
		limit <- struct{}{}
		go func() {
			err := p.syncOne(ctx, t)
			if err != nil {
				err = fmt.Errorf("task=%s: %w", t.ID, err)
			}
			errs <- err
			<-limit
		}()
	}
	for range tasks {
		err = errors.Join(err, <-errs)
	}
	return err
}

/*
taskAllowed
@Description 重新检查来源、发布权和商家状态，不能使用已撤销的配置。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param db *store.Store 当前事务或连接
@Param t model.AgentTask 任务快照
@Return allowed bool 是否允许使用任务结果
*/
func (p *Pipeline) taskAllowed(ctx context.Context, db *store.Store, t model.AgentTask) bool {
	s := p.sourceByID[t.Source]
	mode := agentMode(t.Source)
	if s.ID == "" || mode == "" || t.Shadow != (mode == "shadow") || p.taskVersion(s) != t.Version {
		return false
	}
	state, err := db.GetSourceProgress(ctx, s.ID)
	return err == nil && !state.Disabled && !db.Disabled(ctx, t.Merchant)
}

/*
syncOne
@Description 网络请求期间不持有配置锁或数据库事务。断线时保留原任务等待下次对账。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param old model.AgentTask 本地状态
@Return err error 远端调用或事务错误
*/
func (p *Pipeline) syncOne(ctx context.Context, old model.AgentTask) error {
	path := "/" + old.ID
	e := p.extractor
	if old.Finished != nil {
		code, err := e.taskRequest(ctx, "POST", path+"/ack", nil, nil)
		if err != nil && code != 404 {
			return err
		}
		return p.store.AckTask(ctx, old.ID)
	}
	p.configMu.RLock()
	allowed := p.taskAllowed(ctx, p.store, old)
	p.configMu.RUnlock()
	t := old
	now := time.Now().UTC()
	var out batchOutput
	if !allowed || old.State == "cancelling" {
		t.State = "cancelling"
		code, err := e.taskRequest(ctx, "POST", path+"/cancel", nil, nil)
		if code == 404 {
			t.State = "cancelled"
			t.Ack = true
		} else if err != nil {
			return err
		}
	} else if old.State == "pending" {
		code, err := e.taskRequest(ctx, "POST", "", t.Payload, nil)
		if code == 422 || code == 409 || code == 413 {
			t.State = "failed"
			t.Error = "invalid task"
			t.Ack = true
		} else if err != nil {
			return err
		} else {
			t.State = "queued"
		}
	}
	if !t.Ack {
		var status remoteStatus
		seq := 0
		if n := len(t.Events); n > 0 {
			seq = t.Events[n-1].Seq
		}
		code, err := e.taskRequest(ctx, "GET", path+"?after_seq="+strconv.Itoa(seq), nil, &status)
		if code == 404 {
			t.State = "failed"
			t.Error = "remote task lost"
			t.Ack = true
		} else if err != nil {
			return err
		} else {
			if status.ID != old.ID {
				return errors.New("mismatched task")
			}
			t.Started, t.Heartbeat, t.Progress = status.Started, status.Heartbeat, status.Progress
			t.Usage, t.Error = status.Usage, status.Error
			t.Events = append(t.Events, status.Events...)
			if t.State == "cancelling" {
				if !slices.Contains([]string{"running", "queued", "cancelling"}, status.State) {
					t.State = "cancelled"
				}
			} else {
				t.State = status.State
			}
			// 读取完所有事件之后才接受终态。
			if len(status.Events) == 128 {
				t.State = old.State
			}
		}
	}
	switch t.State {
	case "succeeded", "partial":
		if _, err := e.taskRequest(ctx, "GET", path+"/result", nil, &out); err != nil {
			return err
		}
	case "failed", "timed_out", "cancelled":
	case "running", "queued", "cancelling", "pending":
		if t.State == old.State && len(t.Events) == len(old.Events) && (t.Heartbeat == old.Heartbeat || t.Heartbeat != nil && old.Heartbeat != nil && t.Heartbeat.Equal(*old.Heartbeat)) {
			return nil
		}
		return p.store.SyncTask(ctx, old, &t, nil)
	default:
		return errors.New("unrecognized task state")
	}
	t.Finished = &now
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	return p.store.SyncTask(ctx, old, &t, func(db *store.Store) error {
		if !p.taskAllowed(ctx, db, t) {
			t.State = "cancelled"
			for i := range t.Items {
				t.Items[i].Status = "stale"
			}
			t.Payload = nil
			return nil
		}
		return p.applyBatch(ctx, db, &t, out, now)
	})
}
