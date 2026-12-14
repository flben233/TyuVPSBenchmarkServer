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
	reasoningEffort                 string              // 管理员设置，入队时快照到任务
	campaignNames                   map[string]string   // 仅明确指定的单活动落地页使用固定名称
	syncMu                          sync.Mutex          // 避免并发重复对账
	store                           *store.Store        // 活动和采集状态的持久化入口
	settings                        Settings            // 当前生效的只读配置
	sources                         Settings            // 去除旧商家字段的可导出来源快照
	collector                       collector           // 来源抓取器
	tasks                           taskClient          // 异步任务客户端
	sourceByID                      map[string]Source   // 按来源 ID 查询工作流
	merchantByID                    map[string]Merchant // 按商家 ID 查询条款和推广规则
	merchantHost                    map[string]Merchant // 域名到已确认商家的映射
	update                          time.Duration       // 上新周期及高频来源的图片缓存时长
	publishMu, recheckMu, collectMu sync.Mutex          // 各任务独立互斥，防止同类任务重叠
	enabled                         bool                // 是否启用定时任务
	configMu                        sync.RWMutex        // 保证同一任务只读取一版配置
	importMu                        sync.Mutex          // 串行化配置替换请求
	jobs                            context.Context     // 本版配置下所有任务的取消信号
	stopJobs                        context.CancelFunc  // 导入前通知旧任务退出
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
	// 采集与上新共用默认周期，复查与隐藏使用 Store 的独立默认值。隐藏必须早于永久停追。
	pipeline.update = 30 * time.Minute
	for name, target := range map[string]*time.Duration{"DEALS_UPDATE_INTERVAL": &pipeline.update, "DEALS_RECHECK_INTERVAL": &dealStore.Recheck, "DEALS_HIDE_AFTER": &dealStore.HideAfter} {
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
	if err := pipeline.restoreLegacyVendors(context.Background()); err != nil {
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
	for _, source := range p.settings.Sources {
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
@Modify description 官网只登记一条入口候选，整页由 Agent 访问。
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
	if source.Kind == "page" {
		// 官网以入口为单位。未完成的发现任务保留原版次，防止慢任务被后续轮询覆盖。
		key := hashText("discover", source.ID)
		c, err := p.store.GetCandidate(ctx, key)
		if err != nil {
			return err
		}
		if c.Key == "" || c.Hash == c.ProcessedHash {
			c = model.Candidate{Key: key, SourceID: source.ID, ItemID: "discover", Title: source.Name,
				Document: model.Document{URL: source.URL, Official: true}, Hash: hashText(key, now.UTC().String()), CollectedAt: now.UTC()}
			if err = p.store.SaveCandidate(ctx, c); err != nil {
				return err
			}
		}
		// 生成入口并不证明官网可访问，只有 Agent 结果对账才能更新官网健康状态。
		state.NextPoll = now.Add(source.pollInterval(p.update))
		return p.store.ScheduleDiscovery(ctx, state)
	}
	// 其余来源由 Go 读取增量内容。即便末尾出错，也先保存这一轮已取到的条目。
	var items []sourceItem
	var cursor string
	var fetchErr error
	if box != nil {
		items, cursor, fetchErr = box.read(ctx, source, p.merchantByID[source.Merchant], state.Cursor, now)
	} else {
		items, cursor, fetchErr = p.collector.items(ctx, source, state.Cursor)
	}
	// 详情失败次数按本来源、本轮累计，达到阈值后 keepItem 不再连续请求受阻页面。
	articleFailures := 0
	for _, item := range items {
		if err := p.keepItem(ctx, source, item, now, &articleFailures); err != nil {
			fetchErr = err
			break
		}
	}
	if ctx.Err() != nil {
		// 热导入主动中断旧任务，不计入来源连续失败或发送告警。
		if ctx.Err() == context.Canceled {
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
	// 收件箱和论坛没有新消息很常见；稳定输出条目的站点连续为空才提示检查选择器。
	state.Problem = ""
	if fetchErr == nil && len(items) == 0 && source.Kind != "email" && source.Forum == "" {
		state.EmptyPolls++
	} else {
		state.EmptyPolls = 0
	}
	// 每轮只上报最优先的问题。全部恢复时也要调用 alert，以便发出恢复通知。
	switch {
	case state.Failures >= 3:
		state.Problem = "连续采集失败，请检查来源和选择器"
	case articleFailures >= 2:
		state.Problem = "连续无法读取详情，使用摘要，请检查来源和选择器"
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
@Description 用论坛加主题 ID 跨订阅去重。先比较摘要决定是否下钻，再按实际交给模型的内容判重。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param source Source 当前来源配置
@Param item sourceItem 待保存条目
@Param now time.Time 本轮处理时间
@Param articleFailures *int 本轮正文访问失败计数
@Return err error 失败原因，成功为 nil
@Modify description 单独记录图片快照时间，复用缓存不再依赖内容变更时间。
@Modify description 同一论坛的重复订阅不能仅因工作流不同而覆盖原来源的处理进度。
*/
func (p *Pipeline) keepItem(ctx context.Context, source Source, item sourceItem, now time.Time, articleFailures *int) error {
	if item.Document.Text == "" && len(item.Document.Images) == 0 {
		return nil
	}
	// 同一论坛的多个订阅共享主题键，其余来源各自划分命名空间。键标识条目，Hash 标识内容版本。
	identity := firstText(source.Forum, source.ID)
	key := hashText(identity, item.ID)
	previous, err := p.store.GetCandidate(ctx, key)
	if err != nil {
		return err
	}
	// 时间窗只限制首次发现，已入池的旧帖仍允许更新价格和库存。
	cutoff := now.Add(-14 * 24 * time.Hour)
	if previous.Key == "" && !item.PublishedAt.IsZero() && item.PublishedAt.Before(cutoff) {
		return nil
	}
	// 先算列表摘要指纹，再用正文和图片快照算最终版本；两者分别节省抓取和模型调用。
	previewHash := hashText(hashDocument(item.Document, item.Author), source.Workflow, source.ContentSelector)
	articleReadAt := previous.ArticleReadAt
	articleTriedAt := previous.ArticleTriedAt
	if (source.Kind == "rss" && source.ContentSelector != "") || source.Kind == "forum" {
		// 按上次尝试而非上次成功限频，避免暂时被拦的帖子每轮都重试。
		if previous.PreviewHash == previewHash && now.Sub(previous.ArticleTriedAt) < 12*time.Hour {
			return nil
		}
		if *articleFailures < 2 {
			articleTriedAt = now
			article, err := p.collector.article(ctx, item.Document.URL, source.ContentSelector, source.allowedHosts(), item.Title)
			if err == nil && (strings.TrimSpace(article.Text) != strings.TrimSpace(item.Title) || len(article.Images) > 0) {
				// LET 被回复顶起时列表时间可能很新，拿到首帖时间后再做一次首次发现检查。
				if article.PublishedAt != nil {
					item.PublishedAt = *article.PublishedAt
					if previous.Key == "" && item.PublishedAt.Before(cutoff) {
						return nil
					}
				}
				item.Document = article
				articleReadAt = now
			} else {
				*articleFailures += 1
			}
		}
		// 正文读取失败时只记录尝试时间，不能让列表摘要覆盖之前读到的完整首帖。
		if articleReadAt.Equal(previous.ArticleReadAt) && !articleReadAt.IsZero() {
			return p.store.MarkArticleTried(ctx, previous, articleTriedAt)
		}
	}
	item.Document.Official = source.Merchant != "" && source.Kind != "telegram" && source.Kind != "email"
	// 海报可能原址换图。预览指纹含原始 URL，最终内容指纹使用下载后的图片字节。
	// Telegram 和邮件轮询较频繁，只有预览未变且快照仍新鲜才复用。
	var imagesReadAt time.Time
	if len(item.Document.Images) > 0 {
		cached := previous.PreviewHash == previewHash && !previous.ImagesReadAt.IsZero() && len(previous.Document.Images) > 0
		if cached && (source.Kind == "telegram" || source.Kind == "email") && now.Sub(previous.ImagesReadAt) < p.update {
			item.Document.Images = previous.Document.Images
			imagesReadAt = previous.ImagesReadAt
		} else {
			media := item.Document
			p.images(ctx, source, &media)
			if len(media.Images) > 0 {
				item.Document.Images = media.Images
				imagesReadAt = now
			} else if cached {
				// 暂时下载失败时保留同一预览的快照，不延长缓存；没有可用快照则保留原 URL 供提取时重试。
				item.Document.Images = previous.Document.Images
				imagesReadAt = previous.ImagesReadAt
			}
		}
	}
	content := hashDocument(item.Document, item.Author)
	// 同帖跨订阅时按原来源的工作流比较版本，正文变化或原来源停用才允许接管。
	if owner, ok := p.sourceByID[previous.SourceID]; ok && source.Forum != "" && owner.Forum == source.Forum &&
		owner.ID != source.ID && hashText(content, owner.Workflow) == previous.Hash {
		state, err := p.store.GetSourceProgress(ctx, owner.ID)
		if err != nil {
			return err
		}
		if !state.Disabled && !p.store.Disabled(ctx, owner.Merchant) {
			return nil
		}
	}
	newHash := hashText(content, source.Workflow)
	collectedAt := now
	retryAfter := time.Time{}
	// 同版只刷新抓取元数据，保留原排队位置和退避时间；新版本则重新参与上新。
	if newHash == previous.Hash {
		collectedAt = previous.CollectedAt
		retryAfter = previous.RetryAfter
		if previewHash == previous.PreviewHash && item.PublishedAt.Equal(previous.PublishedAt) &&
			imagesReadAt.Equal(previous.ImagesReadAt) &&
			articleReadAt.Equal(previous.ArticleReadAt) &&
			articleTriedAt.Equal(previous.ArticleTriedAt) {
			return nil
		}
	}
	return p.store.SaveCandidate(ctx, model.Candidate{
		Key:            key,
		SourceID:       source.ID,
		ItemID:         item.ID,
		Title:          item.Title,
		Author:         item.Author,
		PublishedAt:    item.PublishedAt,
		Document:       item.Document,
		PreviewHash:    previewHash,
		Hash:           newHash,
		CollectedAt:    collectedAt,
		ImagesReadAt:   imagesReadAt,
		ArticleReadAt:  articleReadAt,
		ArticleTriedAt: articleTriedAt,
		RetryAfter:     retryAfter,
	})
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
