package store

import (
	"context"
	"errors"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

/*
Enqueue
@Description 同一事务保存请求和逐项占用，拒绝重复调度。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param task model.AgentTask 待提交的任务
@Param actor int64 手动重试操作人
@Return err error 入队失败原因
*/
func (s *Store) Enqueue(ctx context.Context, task model.AgentTask, actor int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 调度查询只能排除当时已占用的条目。自动调度和人工重试同时选中时，以主键插入结果为准。
		for _, item := range task.Items {
			res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.TaskClaim{Key: item.ID, TaskID: task.ID})
			if res.Error != nil {
				return res.Error
			}
			// 任一条目冲突就回滚本批先前的插入，避免留下没有任务的占用，或只投递半批。
			if res.RowsAffected == 0 {
				return ErrClaimed
			}
		}
		// 重试生成新任务，审计记录用 Parent 追溯原任务；两者与占用一起提交。
		if actor != 0 {
			if err := tx.Create(&model.Audit{Actor: actor, Action: "retry", Target: task.ID, Detail: task.Parent}).Error; err != nil {
				return err
			}
		}
		return tx.Create(&task).Error
	})
}

// ErrClaimed 表示批内至少一个条目正在由其他任务处理。
var ErrClaimed = errors.New("task already in progress")

/*
TaskSlots
@Description 按上新、复查分别限制自动在途批次，队列饱和时让剩余条目留在原表，不提前占用。
@Create OpenCode 2026-12-15
@Param ctx context.Context 调度上下文
@Param review bool 是否统计复查通道
@Return slots int 本轮剩余批次数
@Return err error 查询错误
*/
func (s *Store) TaskSlots(ctx context.Context, review bool) (int, error) {
	const perLane = 6
	var n int64
	err := s.db.WithContext(ctx).Model(&model.AgentTask{}).Where("finished IS NULL AND (kind = 'review') = ?", review).Count(&n).Error
	return max(0, perLane-int(n)), err
}

/*
TaskCurrent
@Description 投递和排队时核对批次是否还有有效条目。部分过期仍由逐项对账过滤。
@Create OpenCode 2026-12-15
@Param ctx context.Context 对账上下文
@Param task model.AgentTask 当前批次
@Return current bool 是否仍有未失效的输入
@Return err error 查询错误
*/
func (s *Store) TaskCurrent(ctx context.Context, task model.AgentTask) (bool, error) {
	// 只读条目摘要，避免反复加载图片、工作流和套餐正文。
	query := s.db.WithContext(ctx).Table("deals_agent_tasks AS t, json_each(t.items) AS item").Where("t.id = ?", task.ID)
	if task.Kind == "review" {
		query = query.Joins(`JOIN deals_campaigns AS c ON c.id = json_extract(item.value,'$.ID')`).
			Where(`c.merchant_id = ? AND c.state IN ? AND c.revision = json_extract(item.value,'$.Version')`, task.Merchant, []string{model.Active, model.Hidden, model.Stock})
	} else {
		query = query.Joins(`JOIN deals_candidates AS c ON c.key = json_extract(item.value,'$.ID')`).
			Where(`c.source_id = ? AND c.hash <> c.processed_hash AND c.hash = json_extract(item.value,'$.Version')`, task.Source)
	}
	var n int64
	err := query.Count(&n).Error
	return n > 0, err
}

/*
TaskEnabled
@Description 一次查询核对来源与任务商家的独立开关，区分数据库故障和主动停用。
@Create OpenCode 2026-12-14
@Param ctx context.Context 请求上下文
@Param source string 来源 ID
@Param merchant string 商家 ID，社区提取时为空
@Return enabled bool 是否允许处理
@Return err error 查询错误
*/
func (s *Store) TaskEnabled(ctx context.Context, source, merchant string) (bool, error) {
	var enabled bool
	err := s.db.WithContext(ctx).Raw(`SELECT NOT EXISTS (SELECT 1 FROM deals_source_progress WHERE source_id=? AND disabled)
		AND NOT EXISTS (SELECT 1 FROM deals_vendors WHERE id=? AND disabled)`, source, merchant).Scan(&enabled).Error
	return enabled, err
}

/*
DelayReview
@Description 临时故障短退避，缺证据按正常周期，超预算加倍；连续失败有上限，不延长活动寿命。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param c model.Campaign 当前活动
@Param now time.Time 调度时间
@Param reason string 延迟原因；没有入口不计执行失败
@Return err error 数据库错误
*/
func (s *Store) DelayReview(ctx context.Context, c model.Campaign, now time.Time, reason string) error {
	delay := s.Recheck
	if reason != "no_entry" {
		limit := max(24*time.Hour, s.Recheck)
		switch reason {
		case "transient":
			delay = min(delay, 15*time.Minute)
		case "budget":
			delay = max(delay+min(delay, limit-delay), 30*time.Minute)
		}
		// 逐次翻倍到上限，避免长周期左移导致时长溢出。
		for n := 0; n < c.ReviewFailures && delay < limit; n++ {
			delay += min(delay, limit-delay)
		}
		c.ReviewFailures++
	}
	return s.db.WithContext(ctx).Model(&model.Campaign{}).Where("id = ? AND revision = ?", c.ID, c.Revision).
		Updates(map[string]any{"next_check": now.Add(delay), "review_failures": c.ReviewFailures, "retry_mode": c.RetryMode}).Error
}

/*
Tasks
@Description 对账只读取待处理任务；管理员列表不读取原始输入。
@Create OpenCode 2026-12-12
@Param ctx context.Context 请求上下文
@Param pending bool 是否仅加载对账记录
@Return tasks []model.AgentTask 任务列表
@Return err error 查询错误
*/
func (s *Store) Tasks(ctx context.Context, pending bool) ([]model.AgentTask, error) {
	db := s.db.WithContext(ctx).Omit("Payload")
	var tasks []model.AgentTask
	if pending {
		// 包括已完成业务写入、但远端确认失败的任务，重启后仍要回收它们的断点。
		db = db.Where("ack = false").Order("created_at")
	} else {
		// 管理页只读摘要。Payload 可能包含原文和内联图片。
		db = db.Order("finished IS NULL DESC, created_at DESC").Limit(100)
	}
	err := db.Find(&tasks).Error
	return tasks, err
}

/*
Task
@Description 加载指定任务用于人工重试。
@Create OpenCode 2026-12-12
@Param ctx context.Context 请求上下文
@Param id string 任务标识
@Return task model.AgentTask 任务记录
@Return err error 查询错误
*/
func (s *Store) Task(ctx context.Context, id string) (model.AgentTask, error) {
	var t model.AgentTask
	err := s.db.WithContext(ctx).Where("id = ?", id).Take(&t).Error
	return t, err
}

/*
CancelTask
@Description 标记取消，后续轮询负责通知执行器；本地立即拒绝晚到结果。
@Create OpenCode 2026-12-12
@Param ctx context.Context 请求上下文
@Param id string 任务标识
@Param actor int64 操作人，系统取消为零
@Return err error 写入错误
*/
func (s *Store) CancelTask(ctx context.Context, id string, actor int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 先撤销本地发布权。远端可能仍在执行，此处保留占用，等 syncOne 对账后再放行下一批。
		r := tx.Model(&model.AgentTask{}).Where("id = ? AND finished IS NULL", id).Update("state", "cancelling")
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if actor == 0 {
			return nil
		}
		return tx.Create(&model.Audit{Actor: actor, Action: "cancel", Target: id}).Error
	})
}

/*
SyncTask
@Description 用状态比较防止覆盖取消。业务写入、用量差额、释放占用和结果标记共同提交。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param old model.AgentTask 轮询前的状态
@Param next *model.AgentTask 新快照
@Param apply func(*Store)error 本地事务回调，不得访问网络
@Return err error 对账错误
*/
func (s *Store) SyncTask(ctx context.Context, old model.AgentTask, next *model.AgentTask, apply func(*Store) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 比较轮询前的状态。网络往返期间若管理员已取消或其他对账已完成，本轮快照作废。
		claim := tx.Model(&model.AgentTask{}).Where("id = ? AND state = ? AND finished IS NULL", old.ID, old.State).Update("state", next.State)
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		// 给回调传事务绑定的 Store；误用外层连接会把活动写入和任务完成标记拆成两次提交。
		local := *s
		local.db = tx
		// 中间状态只更新进度和用量；所有终态（含失败、取消）都要处理逐项结果。
		if next.Finished != nil {
			if err := apply(&local); err != nil {
				return err
			}
			// 官网入口仅由 Agent 访问，生成发现候选本身不算成功。
			if next.Kind == "discover" && next.State != "cancelled" {
				updates := map[string]any{"failures": gorm.Expr("failures + 1"), "problem": "Agent 官网核验未完成"}
				if next.State == "succeeded" {
					updates = map[string]any{"last_success": next.Finished, "failures": 0, "problem": ""}
				}
				if err := tx.Model(&model.SourceProgress{}).Where("source_id = ?", next.Source).Updates(updates).Error; err != nil {
					return err
				}
			}
			// 只释放本任务持有的键。后续计费或保存失败会一起回滚；远端 ACK 在提交之后单独重试。
			if err := tx.Where("task_id = ?", next.ID).Delete(&model.TaskClaim{}).Error; err != nil {
				return err
			}
		}
		// Python 返回累计值，按已持久化的快照算增量，避免轮询或断线重连重复计费。
		tokens := next.Usage.Input + next.Usage.Output - old.Usage.Input - old.Usage.Output
		calls := next.Usage.ModelCalls - old.Usage.ModelCalls
		if calls < 0 || tokens < 0 {
			return errors.New("usage regressed")
		}
		failed := next.State == "failed" || next.State == "timed_out"
		if calls > 0 || tokens > 0 || failed {
			// 来源统计将官网发现和候选提取都计入上新，复查单独计数。
			action := next.Kind
			if action == "discover" {
				action = "extract"
			}
			if err := local.usage(ctx, next.Source, action, tokens, calls, failed); err != nil {
				return err
			}
		}
		// 轮询摘要不带原文。只有终态回调可以清空或裁剪重试请求。
		if next.Finished == nil {
			return tx.Omit("Payload").Save(next).Error
		}
		return tx.Save(next).Error
	})
}

/*
AckTask
@Description 回收远端断点后标记确认，并清理过期任务。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param id string 任务标识
@Return err error 写入错误
*/
func (s *Store) AckTask(ctx context.Context, id string) error {
	db := s.db.WithContext(ctx)
	// 只有业务已提交的任务才能确认；保留未确认记录供下一轮继续对账。
	if err := db.Model(&model.AgentTask{}).Where("id = ? AND finished IS NOT NULL", id).Update("ack", true).Error; err != nil {
		return err
	}
	return db.Where("ack AND finished < ?", time.Now().Add(-7*24*time.Hour)).Delete(&model.AgentTask{}).Error
}

/*
Campaign
@Description 重新读取活动以拒绝版本过期的复查结论。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param id string 活动编号
@Return campaign model.Campaign 活动快照
@Return err error 查询错误
*/
func (s *Store) Campaign(ctx context.Context, id string) (model.Campaign, error) {
	var c model.Campaign
	err := s.db.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&c).Error
	return c, err
}
