package model

import "time"

// AgentTask 保存一次批处理的投递、执行和落库状态。原始输入仅供重投，禁止返回给后台。
// 重启后先看 Finished：为空时继续投递或轮询；非空且 Ack 为 false 时只补远端确认。
type AgentTask struct {
	ID           string       `gorm:"primaryKey"` // 与 Python 共用的请求 ID
	Source       string       // 来源 ID
	Version      string       // 工作流和域名授权版本
	Kind         string       // discover、extract 或 review
	Merchant     string       // 商家 ID，社区来源可为空
	LegacyShadow bool         `gorm:"column:shadow;->" json:"-"` // 拒绝升级前尚未结束的对照任务
	Parent       string       // 人工重试关联的原任务
	State        string       // Python 执行状态或投递状态
	CreatedAt    time.Time    // 排队时间
	Started      *time.Time   // 开始执行时间
	Heartbeat    *time.Time   // 最近一次执行器心跳
	Progress     *time.Time   // 最近实际进展
	Finished     *time.Time   // 本地完成对账时间
	Error        string       // 可公开的错误分类
	Usage        AgentUsage   `gorm:"embedded"`                  // 已入账的累计用量
	Events       []AgentEvent `gorm:"serializer:json;type:text"` // 有序脱敏事件
	Items        []TaskItem   `gorm:"serializer:json;type:text"` // 逐项处理结果
	Payload      []byte       `json:"-"`                         // 对账前为完整请求，对账后只保留可重试项
	Ack          bool         `json:"-"`                         // 远端是否已经确认回收
}

// AgentUsage Python 统计的模型和 MCP 实际使用量。
type AgentUsage struct {
	ModelCalls   int `json:"model_calls"`   // 推理次数
	FetchCalls   int `json:"fetch_calls"`   // 网页读取次数
	BrowserCalls int `json:"browser_calls"` // 浏览器操作次数
	Input        int `json:"input_tokens"`  // 输入 token
	Output       int `json:"output_tokens"` // 输出 token
}

// AgentEvent 可展示的执行记录，不保存原始工具参数。
type AgentEvent struct {
	Seq    int       `json:"seq"`           // 断线恢复游标
	At     time.Time `json:"at"`            // 事件时间
	Step   string    `json:"step"`          // 步骤名称
	Tool   string    `json:"tool"`          // 工具名
	Host   string    `json:"host"`          // 访问域名
	MS     int       `json:"ms"`            // 耗时毫秒
	Error  string    `json:"error"`         // 失败类别
	Input  int       `json:"input_tokens"`  // 本轮输入
	Output int       `json:"output_tokens"` // 本轮输出
}

// TaskItem 仅记录候选或活动标识和校验后的摘要。
type TaskItem struct {
	ID       string        // 候选键或活动 ID
	Version  string        // 候选哈希或活动修订号
	Status   string        // 应用、跳过、待重试或版本失效
	Count    int           // 校验通过的报价数
	Summary  string        // 复查结论或报价摘要
	Evidence []string      // 已采信的证据域名或邮件标记
	Coupons  []CouponCheck `json:"Coupons,omitempty"` // 管理端可见的脱敏验券摘要
}

// CouponCheck 仅记录校验状态和可信金额，不持久化购物车页面、会话、输入框或原始引文。
type CouponCheck struct {
	OptionID uint   `json:"OptionID"` // 对应套餐
	Status   string `json:"Status"`   // 核验结果或无法确认的分类
	Before   string `json:"Before"`   // 使用前实付价
	After    string `json:"After"`    // 使用后实付价
	Currency string `json:"Currency"` // 结算币种
	Months   int    `json:"Months"`   // 付款周期月数
}

// TaskClaim 在 Enqueue 和 SyncTask 两次事务之间持久占用一个条目，不持有跨网络请求的数据库锁。
// Key 不含版本：采集仍可更新内容，但新版本要等旧任务释放占用；晚到结果由 TaskItem.Version 拦截。
// 没有租约或心跳过期机制。排查积压时按 TaskID 查看任务状态，不能仅因心跳超时就删占用。
type TaskClaim struct {
	Key    string `gorm:"primaryKey"` // 上新用 Candidate.Key 的哈希串，复查用 Campaign.ID 的十进制串
	TaskID string `gorm:"index"`      // 同一批次共用任务 ID，终态提交时整批释放
}

// TableName
// @Description 固定任务表名
// @Create OpenCode 2026-12-12
// @Return name string 表名
func (AgentTask) TableName() string { return "deals_agent_tasks" }

// TableName
// @Description 固定占用表名
// @Create OpenCode 2026-12-12
// @Return name string 表名
func (TaskClaim) TableName() string { return "deals_task_claims" }
