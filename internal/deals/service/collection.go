// Package service 协调优惠采集、提取、发布、复查与来源管理。
//
// 阅读主线从 jobs.go 开始。Collect 写入候选，Publish 按候选版本组批；
// Recheck 先推进活动生命周期，再按活动修订号组批。两条路径都经 enqueue 写入本地任务。
// SyncTasks 独立投递和轮询，终态由 applyBatch 在 Store.SyncTask 的事务中逐项核验。
// 这里的 Pipeline.Publish 只排队，真正合并活动、套餐和证据的是 store.Store.Publish。
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"

	"gorm.io/gorm"
)

// Pipeline 同一 SQLite 库上共享配置的采集、发布和复查任务。
type Pipeline struct {
	Preview                         bool               // 仅供独立的内存预览实例使用
	*registry                                          // 同一版本的来源、商家与授权索引
	reasoningEffort                 string             // 管理员设置，入队时快照到任务
	syncMu                          sync.Mutex         // 避免并发重复对账
	nextQueuePoll                   time.Time          // 长时间排队的任务降低轮询频率
	store                           *store.Store       // 活动和采集状态的持久化入口
	collector                       collector          // 来源抓取器
	tasks                           taskClient         // 异步任务客户端
	collect                         time.Duration      // 采集定时入口周期
	publish                         time.Duration      // 候选消费定时入口周期
	update                          time.Duration      // 上新水位及来源默认轮询周期
	publishMu, recheckMu, collectMu sync.Mutex         // 各任务独立互斥，防止同类任务重叠
	enabled                         bool               // 是否启用定时任务
	configMu                        sync.RWMutex       // 保证同一任务只读取一版配置
	importMu                        sync.Mutex         // 串行化配置替换请求
	jobs                            context.Context    // 本版配置下所有任务的取消信号
	stopJobs                        context.CancelFunc // 导入前通知旧任务退出
}

/*
Open
@Description 从 SQLite 恢复来源；显式传入的清单用于隔离预览和测试。空库不会自动导入来源。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param db *gorm.DB 共用 SQLite 连接
@Param settings Settings 完整来源及商家配置
@Param modelURL string 模型服务地址
@Param modelToken string 内部访问令牌
@Param sourceClient *http.Client 网页客户端，空值使用受限公网传输
@Return pipeline *Pipeline 初始化后的任务管线
@Return err error 失败原因，成功为 nil
@Modify description 启动时从 SQLite 恢复配置，空库不自动添加来源。
*/
func Open(db *gorm.DB, settings Settings, modelURL, modelToken string, sourceClient *http.Client) (*Pipeline, error) {
	if err := settings.validate(); err != nil {
		return nil, err
	}
	settings = settings.normalize()
	dealStore, err := store.Open(db)
	if err != nil {
		return nil, err
	}
	// 预览可注入离线抓取器。公网采集和带内网令牌的任务请求必须使用不同客户端。
	if sourceClient == nil {
		sourceClient = publicHTTPClient()
	}
	pipeline := &Pipeline{
		store:     dealStore,
		collector: collector{client: sourceClient},
		tasks:     newTaskClient(modelURL, modelToken),
	}
	// 采集、候选消费、上新水位和复查各自使用独立周期。隐藏必须早于永久停追。
	pipeline.collect, pipeline.publish, pipeline.update = 5*time.Minute, 5*time.Minute, 30*time.Minute
	for name, target := range map[string]*time.Duration{
		"DEALS_COLLECT_INTERVAL": &pipeline.collect,
		"DEALS_PUBLISH_INTERVAL": &pipeline.publish,
		"DEALS_UPDATE_INTERVAL":  &pipeline.update,
		"DEALS_RECHECK_INTERVAL": &dealStore.Recheck,
		"DEALS_HIDE_AFTER":       &dealStore.HideAfter,
	} {
		if raw := os.Getenv(name); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d < time.Minute || (name == "DEALS_HIDE_AFTER" && d >= model.TrackingLimit) {
				return nil, fmt.Errorf("invalid %s", name)
			}
			*target = d
		}
	}
	// 恢复来源、商家与配置取消信号后，Pipeline 才可接受调度。
	if err := pipeline.loadRegistry(settings); err != nil {
		return nil, err
	}
	return pipeline, nil
}

/*
Collect
@Description 并发轮询到期来源，同一轮邮件来源复用只读连接，不触发模型。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Modify description 将采集绑定到当前配置的取消信号。
*/
func (p *Pipeline) Collect(ctx context.Context, now time.Time) {
	// 同类轮询不排队等待；下次仍按每个来源的 NextPoll 补采。
	if !p.collectMu.TryLock() {
		return
	}
	defer p.collectMu.Unlock()
	ctx, done := p.jobContext(ctx)
	defer done()
	// 网页来源最多四路并发；邮件先分流，避免同一 IMAP 连接交错执行命令。
	var wg sync.WaitGroup
	parallel := make(chan struct{}, 4)
	var mailSources []Source
	for _, source := range p.feeds {
		if source.Kind == "email" {
			mailSources = append(mailSources, source)
			continue
		}
		// 等并发名额时也响应热导入。退出前等已启动的任务停止使用旧索引。
		select {
		case parallel <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		// 单个站点超时只影响该来源，不中断其他来源。
		wg.Go(func() {
			defer func() { <-parallel }()
			deadline, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			if err := p.collectSource(deadline, source, now.UTC(), nil); err != nil {
				log.Printf("deals source %s: %v", source.ID, err)
			}
		})
	}
	// 所有邮件来源共用一次只读登录和一个总时限，各自维护 UID 游标。
	if len(mailSources) > 0 {
		deadline, cancel := context.WithTimeout(ctx, 90*time.Second)
		var box mailbox
		for _, s := range mailSources {
			if err := p.collectSource(deadline, s, now.UTC(), &box); err != nil {
				log.Printf("deals mail %s: %v", s.ID, err)
			}
		}
		box.close()
		cancel()
	}
	wg.Wait()
}

/*
collectSource
@Description 跳过停用或未到期的源，成功保存所有条目后才推进游标。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param now time.Time 本轮处理时间
@Param box *mailbox 共享只读邮箱会话，网页源传空
@Return err error 失败原因，成功为 nil
@Modify description 主动切换配置时不记录来源故障。
@Modify description 官网先由 Go 抓取并比较内容指纹，仅变化时生成发现候选。
*/
func (p *Pipeline) collectSource(ctx context.Context, source Source, now time.Time, box *mailbox) error {
	// 先检查来源和商家开关，停用期间不推进游标或下次轮询时间。
	state, err := p.store.GetSourceProgress(ctx, source.ID)
	if err != nil {
		return err
	}
	if state.Disabled || now.Before(state.NextPoll) || p.store.Disabled(ctx, source.Merchant) {
		return nil
	}
	// 所有来源都由 Go 读取公开内容。即便末尾出错，也先保存这一轮已取到的条目。
	var items []sourceItem
	var cursor string
	var fetchErr error
	if box != nil {
		items, cursor, fetchErr = box.read(ctx, source, p.merchantByID[source.Merchant], state.Cursor, now)
	} else {
		items, cursor, fetchErr = p.collector.items(ctx, source, state.Cursor)
	}
	for _, item := range items {
		if err := p.keepItem(ctx, source, item, now); err != nil {
			fetchErr = err
			break
		}
	}
	if ctx.Err() != nil {
		// 热导入主动中断旧任务，不计入来源连续失败或发送告警。
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		fetchErr = ctx.Err()
		// 超时需要记录失败，另给 SQLite 一小段时间写入状态，不能复用已超时的上下文。
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
	}
	// 整轮成功才推进游标；失败从旧游标重读，已保存部分通过候选键去重。
	interval := source.pollInterval(p.update)
	nextPoll := now.Add(interval)
	if fetchErr != nil {
		state.Failures++
		nextPoll = now.Add(min(interval, 15*time.Minute))
	} else {
		state.LastSuccess = &now
		state.Failures = 0
		state.Cursor = cursor
	}
	// 收件箱、论坛和配置分类过滤的订阅可能整轮无匹配；其余站点连续为空才提示检查页面结构。
	state.Problem = ""
	if fetchErr == nil && len(items) == 0 && source.Kind != "email" && source.Forum == "" && (source.Kind != "rss" || len(source.Categories) == 0) {
		state.EmptyPolls++
	} else {
		state.EmptyPolls = 0
	}
	// 每轮只上报最优先的问题。全部恢复时也要调用 alert，以便发出恢复通知。
	switch {
	case state.Failures >= 3:
		state.Problem = "连续采集失败，请检查来源和选择器"
	case state.EmptyPolls >= 3:
		state.Problem = "连续未读到来源条目，请检查页面结构"
	case p.store.Backlogged(ctx, source.ID, now.Add(-max(2*p.update, time.Hour))):
		state.Problem = "存在超过两个上新周期未完成的候选"
	}
	p.alert(ctx, &state, now)
	state.NextPoll = nextPoll
	if err := p.store.SaveSourceProgress(ctx, state); err != nil {
		return err
	}
	return fetchErr
}

/*
keepItem
@Description RSS/Atom 按帖子首次入池，邮件、Telegram 和官网沿用可更新的内容快照。
@Create OpenCode 2026-12-15
@Param ctx context.Context 采集上下文
@Param source Source 来源
@Param item sourceItem 订阅条目
@Param now time.Time 轮询时间
@Return err error 保存错误
@Modify description 官网按页面内容哈希检测变化，未变化不生成新候选版本。
*/
func (p *Pipeline) keepItem(ctx context.Context, source Source, item sourceItem, now time.Time) error {
	next := model.Candidate{Key: hashText(source.ID, item.ID), SourceID: source.ID, ItemID: item.ID,
		Title: item.Title, Author: item.Author, PublishedAt: item.PublishedAt, Document: item.Document, CollectedAt: now}
	next.Document.Official = source.Kind == "page" || (source.Merchant != "" && source.Kind != "telegram" && source.Kind != "email")
	if source.Kind == "rss" {
		// 只保存订阅自带内容。图片在实际投递前下载，重复轮询不读取详情或海报。
		link := canonicalURL(item.Document.URL)
		next.FeedURL = &link
		next.Key = hashText(firstText(source.Forum, source.ID), item.ID)
		next.Hash = next.Key
		return p.store.SaveCandidate(ctx, next)
	}
	if source.Kind == "page" {
		// 保留官网入口的既有候选键，旧任务和进度可以自然衔接。
		next.Key = hashText("discover", source.ID)
	}
	previous, err := p.store.GetCandidate(ctx, next.Key)
	if err != nil {
		return err
	}
	if source.Kind == "telegram" && previous.Key == "" && !item.PublishedAt.IsZero() && item.PublishedAt.Before(now.Add(-14*24*time.Hour)) {
		return nil
	}
	if source.Kind == "page" {
		// 页面图片由 Agent 实际访问时处理；这里只用清洗后的内容指纹判断是否变化。
		next.Hash = hashText(hashDocument(next.Document, next.Author), source.Workflow)
		next.PreviewHash = next.Hash
		if next.Hash == previous.Hash {
			return nil
		}
		return p.store.SaveCandidate(ctx, next)
	}
	next.PreviewHash = hashText(hashDocument(next.Document, next.Author), source.Workflow, source.ContentSelector)
	p.refreshImages(ctx, source, &next, previous)
	next.Hash = hashText(hashDocument(next.Document, next.Author), source.Workflow)
	if next.Hash == previous.Hash && next.PreviewHash == previous.PreviewHash && next.PublishedAt.Equal(previous.PublishedAt) && next.ImagesReadAt.Equal(previous.ImagesReadAt) {
		return nil
	}
	return p.store.SaveCandidate(ctx, next)
}

/*
refreshImages
@Description 使用图片字节计算版本；临时失败只回退到同一预览的旧快照，不延长缓存。
@Create OpenCode 2026-12-14
@Param ctx context.Context 采集上下文
@Param source Source 来源配置
@Param next *model.Candidate 本轮候选
@Param previous model.Candidate 上次持久化快照
*/
func (p *Pipeline) refreshImages(ctx context.Context, source Source, next *model.Candidate, previous model.Candidate) {
	if len(next.Document.Images) == 0 {
		return
	}
	cached := previous.PreviewHash == next.PreviewHash && !previous.ImagesReadAt.IsZero() && len(previous.Document.Images) > 0
	fresh := (source.Kind == "telegram" || source.Kind == "email") && next.CollectedAt.Sub(previous.ImagesReadAt) < p.update
	if !cached || !fresh {
		media := next.Document
		p.images(ctx, source, &media)
		if len(media.Images) > 0 {
			next.Document.Images, next.ImagesReadAt = media.Images, next.CollectedAt
			return
		}
	}
	if cached {
		next.Document.Images, next.ImagesReadAt = previous.Document.Images, previous.ImagesReadAt
	}
}

/*
hashDocument
@Description 规范空白和链接次序，对正文、图片和视图生成内容指纹。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param document model.Document 当前证据快照
@Param author string 发布者账号
@Return hash string 文档指纹
*/
func hashDocument(document model.Document, author string) string {
	// 链接顺序和排版空白不产生新版本；图片顺序影响模型引用的编号，必须保留。
	links := slices.Clone(document.Links)
	slices.Sort(links)
	encoded, _ := json.Marshal(links)
	return hashText(document.URL, strings.Join(strings.Fields(document.Text), " "), string(encoded), author, strings.Join(document.Images, ","), document.View)
}

/*
hashText
@Description 用零字节分隔各段，计算 SHA-256，避免相邻字段边界混淆。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param parts ...string 按顺序参与计算的字段
@Return hash string 十六进制摘要
*/
func hashText(parts ...string) string {
	// 用分隔符保留字段边界，避免不同字段组合拼出相同的输入串。
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}
