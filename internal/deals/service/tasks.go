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

// batchOutput 将模型回答和工具证据分开传输。
type batchOutput struct {
	Results   []decision       // 逐项结论
	Documents []model.Document // 执行器独立记录的实际访问快照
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
func (e taskClient) taskRequest(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	if e.token == "" {
		return 0, errModelUnavailable
	}
	// 这里只限制一次协议请求，模型执行可跨越多次轮询。
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.endpoint+path, bytes.NewReader(body))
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
	// 调用方按 HTTP 状态决定是否重试；不把可能含原文或凭据的错误响应写入日志。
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
	// 用独立进度记录保存执行器告警冷却时间，避免覆盖真实来源的采集健康状态。
	monitor, err := p.store.GetSourceProgress(ctx, "agent:queue")
	if err != nil {
		return
	}
	now := time.Now().UTC()
	monitor.Problem = ""
	// 未完成任务逐个检查；已完成任务每个来源只看最近一次，避免旧失败覆盖后续恢复。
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
	// 预算耗尽影响所有来源，优先展示。恢复后仍需执行一次 alert 清除告警状态。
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
	// 整轮互斥，避免两个轮询者从相同事件游标出发并重复记账。
	if !p.syncMu.TryLock() {
		return nil
	}
	defer p.syncMu.Unlock()
	tasks, err := p.store.Tasks(ctx, true)
	if err != nil {
		return err
	}
	// 最多四个任务并发访问执行器。结果通道能容纳整轮错误，单个任务失败不阻塞其他任务。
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
	// 升级前未完成的对照任务只能取消，绝不能取得发布权。
	if t.LegacyShadow || s.ID == "" || p.taskVersion(s) != t.Version {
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
	e := p.tasks
	// 本地终态已经提交，绝不能再取结果或重复发布。远端若已清理，404 也视作确认成功。
	if old.Finished != nil {
		code, err := e.taskRequest(ctx, "POST", path+"/ack", nil, nil)
		if err != nil && code != 404 {
			return err
		}
		return p.store.AckTask(ctx, old.ID)
	}
	// 网络调用前只短暂读取当前授权；拿到结果后还要在业务事务中复查一次。
	p.configMu.RLock()
	allowed := p.taskAllowed(ctx, p.store, old)
	p.configMu.RUnlock()
	t := old
	now := time.Now().UTC()
	var out batchOutput
	if !allowed || old.State == "cancelling" {
		// 取消优先于首次投递。远端不存在时可直接完成；存在时仍需轮询到终态并结算用量。
		t.State = "cancelling"
		code, err := e.taskRequest(ctx, "POST", path+"/cancel", nil, nil)
		if code == 404 {
			t.State = "cancelled"
			t.Ack = true
		} else if err != nil {
			return err
		}
	} else if old.State == "pending" {
		// POST 超时不代表远端没收到。瞬时错误保持 pending，下轮原样重投，由 Python 按 ID 去重。
		code, err := e.taskRequest(ctx, "POST", "", t.Payload, nil)
		// 请求格式、大小或幂等冲突无法靠相同请求修复，不再等待远端结果。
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
		// 从最后一条已落库事件继续。心跳、进度和用量是完整快照，事件则只追加增量。
		var status remoteStatus
		seq := 0
		if n := len(t.Events); n > 0 {
			seq = t.Events[n-1].Seq
		}
		code, err := e.taskRequest(ctx, "GET", path+"?after_seq="+strconv.Itoa(seq), nil, &status)
		if code == 404 {
			// 已投递任务丢失时结束本次尝试，不能假定远端从未执行过购物车等操作。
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
				// 即使远端恰好成功，本地取消也不能转回 succeeded 并获得发布权。
				if !slices.Contains([]string{"running", "queued", "cancelling"}, status.State) {
					t.State = "cancelled"
				}
			} else {
				t.State = status.State
			}
			// 执行器每页最多返回 128 条。满页时保留旧状态继续翻页，防止遗漏尾部工具失败事件。
			if len(status.Events) == 128 {
				t.State = old.State
			}
		}
	}
	switch t.State {
	case "succeeded", "partial":
		// 结果可重复读取。取结果失败时不提交终态、不释放占用，下轮仍能从原快照继续。
		if _, err := e.taskRequest(ctx, "GET", path+"/result", nil, &out); err != nil {
			return err
		}
	case "failed", "timed_out", "cancelled":
		// 没有可采信的模型输出，仍走下方终态事务安排重试或标记失效。
	case "running", "queued", "cancelling", "pending":
		// 没有状态、事件或心跳变化时跳过空写。中间态不运行 applyBatch。
		if t.State == old.State && len(t.Events) == len(old.Events) && (t.Heartbeat == old.Heartbeat || t.Heartbeat != nil && old.Heartbeat != nil && t.Heartbeat.Equal(*old.Heartbeat)) {
			return nil
		}
		return p.store.SyncTask(ctx, old, &t, nil)
	default:
		return errors.New("unrecognized task state")
	}
	// 至此网络阶段结束。先取配置读锁再开 SQLite 事务，和热导入保持一致的加锁顺序。
	t.Finished = &now
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	return p.store.SyncTask(ctx, old, &t, func(db *store.Store) error {
		if !p.taskAllowed(ctx, db, t) {
			// 配置变更或来源停用后，旧请求既不能发布，也不能作为人工重试的输入。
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
