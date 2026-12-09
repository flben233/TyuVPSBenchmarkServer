package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"

	"gorm.io/gorm"
)

var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

type Pipeline struct {
	store        *store.Store
	settings     Settings
	collector    collector
	extractor    extractor
	sourceByID   map[string]Source
	merchantByID map[string]Merchant
	merchantHost map[string]Merchant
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
	for _, source := range settings.Sources {
		pipeline.sourceByID[source.ID] = source
	}
	for _, merchant := range settings.Merchants {
		pipeline.merchantByID[merchant.ID] = merchant
		for _, host := range merchant.Hosts {
			pipeline.merchantHost[host] = merchant
		}
	}
	return pipeline, nil
}

// Collect fetches due sources without invoking the model.
func (p *Pipeline) Collect(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	parallel := make(chan struct{}, 4)
	for _, source := range p.settings.Sources {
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
			if err := p.collectSource(deadline, source, now.UTC()); err != nil {
				log.Printf("deals source %s: %v", source.ID, err)
			}
		})
	}
	wg.Wait()
}

func (p *Pipeline) collectSource(ctx context.Context, source Source, now time.Time) error {
	state, err := p.store.GetSourceProgress(ctx, source.ID)
	if err != nil {
		return err
	}
	if now.Before(state.NextPoll) {
		return nil
	}
	items, cursor, fetchErr := p.collector.items(ctx, source, state.Cursor)
	articleFailures := 0
	for _, item := range items {
		if err := p.keepItem(ctx, source, item, now, &articleFailures); err != nil {
			return err
		}
	}
	interval := source.pollInterval()
	nextPoll := now.Add(interval)
	if fetchErr != nil {
		nextPoll = now.Add(min(interval, 15*time.Minute))
	} else {
		state.Cursor = cursor
		if source.Interval == "" && interval == 24*time.Hour {
			tomorrow := now.In(shanghai).AddDate(0, 0, 1)
			nextPoll = time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 8, 50, 0, 0, shanghai).UTC()
		}
	}
	state.NextPoll = nextPoll
	if err := p.store.SaveSourceProgress(ctx, state); err != nil {
		return err
	}
	return fetchErr
}

func (p *Pipeline) keepItem(ctx context.Context, source Source, item sourceItem, now time.Time, articleFailures *int) error {
	if item.Document.Text == "" {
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
	previewHash := hashDocument(item.Document, item.Author)
	articleReadAt := previous.ArticleReadAt
	articleTriedAt := previous.ArticleTriedAt
	if (source.Kind == "rss" && source.ContentSelector != "") || source.Kind == "forum" {
		if previous.PreviewHash == previewHash && now.Sub(previous.ArticleTriedAt) < 12*time.Hour {
			return nil
		}
		if *articleFailures < 2 {
			articleTriedAt = now
			article, err := p.collector.article(ctx, item.Document.URL, source.ContentSelector, source.allowedHosts(), item.Title)
			if err == nil && strings.TrimSpace(article.Text) != strings.TrimSpace(item.Title) {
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
	item.Document.Official = source.Merchant != "" && source.Kind != "telegram"
	newHash := hashDocument(item.Document, item.Author)
	collectedAt := now
	retryAfter := time.Time{}
	if newHash == previous.Hash {
		collectedAt = previous.CollectedAt
		retryAfter = previous.RetryAfter
		if previewHash == previous.PreviewHash && item.PublishedAt.Equal(previous.PublishedAt) &&
			articleReadAt.Equal(previous.ArticleReadAt) &&
			articleTriedAt.Equal(previous.ArticleTriedAt) {
			if item.Document.Official && previous.ProcessedHash == newHash {
				evidenceKey := hashText("website", canonicalURL(item.Document.URL))
				return p.store.RefreshVerification(ctx, evidenceKey, hashDocument(item.Document, ""), now)
			}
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
	return hashText(document.URL, strings.Join(strings.Fields(document.Text), " "), string(encoded), author)
}

func hashText(parts ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}
