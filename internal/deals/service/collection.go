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

type Pipeline struct {
	store                           *store.Store
	settings                        Settings
	collector                       collector
	extractor                       extractor
	sourceByID                      map[string]Source
	merchantByID                    map[string]Merchant
	merchantHost                    map[string]Merchant
	update                          time.Duration
	publishMu, recheckMu, collectMu sync.Mutex
}

// Open initializes the scheduled collection and publication pipeline.
// A nil source client uses the production public-only HTTP transport.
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
		store:        dealStore,
		settings:     settings,
		collector:    collector{client: sourceClient},
		extractor:    newExtractor(modelURL, modelToken),
		sourceByID:   make(map[string]Source, len(settings.Sources)),
		merchantByID: make(map[string]Merchant, len(settings.Merchants)),
		merchantHost: make(map[string]Merchant),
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
	for _, source := range settings.Sources {
		pipeline.sourceByID[source.ID] = source
	}
	for _, merchant := range settings.Merchants {
		if err := dealStore.Register(model.Vendor{ID: merchant.ID, Name: merchant.Name, Host: merchant.Hosts[0], Manual: true}); err != nil {
			return nil, err
		}
		pipeline.merchantByID[merchant.ID] = merchant
		for _, host := range merchant.Hosts {
			pipeline.merchantHost[host] = merchant
		}
	}
	return pipeline, nil
}

// Collect fetches due sources without invoking the model.
func (p *Pipeline) Collect(ctx context.Context, now time.Time) {
	if !p.collectMu.TryLock() {
		return
	}
	defer p.collectMu.Unlock()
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

func (p *Pipeline) collectSource(ctx context.Context, source Source, now time.Time, box *mailbox) error {
	state, err := p.store.GetSourceProgress(ctx, source.ID)
	if err != nil {
		return err
	}
	if state.Disabled || now.Before(state.NextPoll) || p.store.Disabled(ctx, source.Merchant) {
		return nil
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
	// Stable marketing image URLs can be overwritten in place. Snapshot the bytes
	// used for hashing so the model sees exactly the same version.
	if len(item.Document.Images) > 0 {
		if previous.PreviewHash == previewHash && (source.Kind == "telegram" || source.Kind == "email") && now.Sub(previous.CollectedAt) < p.update {
			item.Document.Images = previous.Document.Images
		} else {
			media := item.Document
			p.images(ctx, source, &media)
			if len(media.Images) > 0 {
				item.Document.Images = media.Images
			} else if previous.PreviewHash == previewHash && len(previous.Document.Images) > 0 {
				item.Document.Images = previous.Document.Images
			}
		}
	}
	newHash := hashText(hashDocument(item.Document, item.Author), source.Workflow)
	collectedAt := now
	retryAfter := time.Time{}
	if newHash == previous.Hash {
		collectedAt = previous.CollectedAt
		retryAfter = previous.RetryAfter
		if previewHash == previous.PreviewHash && item.PublishedAt.Equal(previous.PublishedAt) &&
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
		ArticleReadAt:  articleReadAt,
		ArticleTriedAt: articleTriedAt,
		RetryAfter:     retryAfter,
	})
}

func hashDocument(document model.Document, author string) string {
	links := slices.Clone(document.Links)
	slices.Sort(links)
	encoded, _ := json.Marshal(links)
	return hashText(document.URL, strings.Join(strings.Fields(document.Text), " "), string(encoded), author, strings.Join(document.Images, ","), document.View)
}

func hashText(parts ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}
