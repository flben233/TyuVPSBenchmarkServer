package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
)

func AdminOverview(ctx context.Context) (any, error) {
	p := scheduled
	if p == nil {
		return nil, ErrStoreUnavailable
	}
	data, err := p.store.Overview(ctx)
	if err != nil {
		return nil, err
	}
	statuses := map[string]model.SourceProgress{}
	for _, v := range data.Sources {
		v.Cursor = ""
		statuses[v.SourceID] = v
	}
	var sources []any
	for _, s := range p.settings.Sources {
		sources = append(sources, map[string]any{"id": s.ID, "name": s.Name, "version": hashText(s.Workflow, s.ContentSelector, s.ItemSelector)[:8], "pending": data.Pending[s.ID], "state": statuses[s.ID]})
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
	return map[string]any{"campaigns": data.Campaigns, "details": details, "merchants": data.Merchants, "sources": sources, "audit": data.Audit, "paths": paths}, err
}

func Manage(ctx context.Context, actor int64, r request.Manage) error {
	p := scheduled
	if p == nil {
		return ErrStoreUnavailable
	}
	r.Title = strings.TrimSpace(r.Title)
	switch r.Action {
	case "source", "collect":
		if _, ok := p.sourceByID[r.Key]; !ok {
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
