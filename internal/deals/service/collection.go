// Package service 协调优惠采集、提取、发布、复查与来源管理。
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
	if sourceClient == nil {
		sourceClient = publicHTTPClient()
	}
	pipeline := &Pipeline{
		store:     dealStore,
		collector: collector{client: sourceClient},
		tasks:     newTaskClient(modelURL, modelToken),
	}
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
	if !p.collectMu.TryLock() {
		return
	}
	defer p.collectMu.Unlock()
	ctx, done := p.jobContext(ctx)
	defer done()
	var wg sync.WaitGroup
	parallel := make(chan struct{}, 4)
	var mailSources []Source
	for _, source := range p.settings.Sources {
		if source.Kind == "email" {
			mailSources = append(mailSources, source)
			continue
		}
		select {
		case parallel <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-parallel }()
			deadline, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			if err := p.collectSource(deadline, source, now.UTC(), nil); err != nil {
				log.Printf("deals source %s: %v", source.ID, err)
			}
		})
	}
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
		state.NextPoll = now.Add(source.pollInterval(p.update))
		return p.store.ScheduleDiscovery(ctx, state)
	}
	var items []sourceItem
	var cursor string
	var fetchErr error
	if box != nil {
		items, cursor, fetchErr = box.read(ctx, source, p.merchantByID[source.Merchant], state.Cursor, now)
	} else {
		items, cursor, fetchErr = p.collector.items(ctx, source, state.Cursor)
	}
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
		// The timeout itself is a source failure. Give SQLite a separate deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
	}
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
	state.Problem = ""
	if fetchErr == nil && len(items) == 0 && source.Kind != "email" && source.Forum == "" {
		state.EmptyPolls++
	} else {
		state.EmptyPolls = 0
	}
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
	identity := firstText(source.Forum, source.ID)
	key := hashText(identity, item.ID)
	previous, err := p.store.GetCandidate(ctx, key)
	if err != nil {
		return err
	}
	cutoff := now.Add(-14 * 24 * time.Hour)
	if previous.Key == "" && !item.PublishedAt.IsZero() && item.PublishedAt.Before(cutoff) {
		return nil
	}
	previewHash := hashText(hashDocument(item.Document, item.Author), source.Workflow, source.ContentSelector)
	articleReadAt := previous.ArticleReadAt
	articleTriedAt := previous.ArticleTriedAt
	if (source.Kind == "rss" && source.ContentSelector != "") || source.Kind == "forum" {
		if previous.PreviewHash == previewHash && now.Sub(previous.ArticleTriedAt) < 12*time.Hour {
			return nil
		}
		if *articleFailures < 2 {
			articleTriedAt = now
			article, err := p.collector.article(ctx, item.Document.URL, source.ContentSelector, source.allowedHosts(), item.Title)
			if err == nil && (strings.TrimSpace(article.Text) != strings.TrimSpace(item.Title) || len(article.Images) > 0) {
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
		// A blocked or missing first post must not replace a previously read one with a teaser.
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
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}
