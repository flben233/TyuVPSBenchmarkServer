// Preview one source in a disposable in-memory database. With -fixtures the
// collector is limited to a JSON object mapping public URLs to HTML/RSS.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type fixtures map[string]string

/*
RoundTrip
@Description 从离线样本返回响应，未登记的 URL 不能回退到真实网络。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param r *http.Request 待回放的网络请求
@Return response *http.Response 测试或回放响应
@Return err error 失败原因，成功为 nil
*/
func (f fixtures) RoundTrip(r *http.Request) (*http.Response, error) {
	body, ok := f[r.URL.String()]
	if !ok {
		return nil, errors.New("missing fixture")
	}
	log.Print("fixture: ", r.URL.Redacted())
	return &http.Response{StatusCode: 200, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
}

/*
main
@Description 用显式清单在内存库预览单源，可选调用内网模型处理首批候选。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Modify description 增加必填的清单文件参数。
@Modify description 增加在线 Agent 预览与事件打印，禁止混用离线网页模式。
*/
func main() {
	id := flag.String("source", "", "single source ID (required)")
	path := flag.String("config", "", "path to the sources.json to preview (required)")
	fixture := flag.String("fixtures", "", "JSON file mapping URLs to source content")
	extract := flag.Bool("extract", false, "use the configured internal Deals API")
	agent := flag.Bool("agent", false, "submit to the online Deals agent and wait for results")
	flag.Parse()
	os.Unsetenv("DEALS_AGENT_SOURCES")
	os.Unsetenv("DEALS_SHADOW_SOURCES")
	if *agent {
		if *fixture != "" {
			log.Fatal("-agent uses remote MCP and cannot be combined with -fixtures")
		}
		os.Setenv("DEALS_AGENT_SOURCES", *id)
		*extract = true
	}
	if *path == "" {
		log.Fatal("specify -config sources.json")
	}
	cfg, err := service.LoadSettings(*path)
	if err != nil {
		log.Fatal(err)
	}
	i := slices.IndexFunc(cfg.Sources, func(s service.Source) bool { return s.ID == *id })
	if i < 0 {
		log.Fatal("choose -source from the registry")
	}
	cfg.Sources = cfg.Sources[i : i+1]
	var client *http.Client
	if *fixture != "" {
		if cfg.Sources[0].Kind == "email" {
			log.Fatal("IMAP cannot be replayed as HTML")
		}
		os.Unsetenv("DEALS_BROWSER_URL")
		b, err := os.ReadFile(*fixture)
		if err != nil {
			log.Fatal(err)
		}
		var f fixtures
		if err = json.Unmarshal(b, &f); err != nil {
			log.Fatal(err)
		}
		client = &http.Client{Transport: f}
	}
	os.Unsetenv("DEALS_NOTIFY_URL")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		log.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		log.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()
	p, err := service.Open(db, cfg, os.Getenv("DEALS_LLM_URL"), os.Getenv("DEALS_INTERNAL_TOKEN"), client)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	p.Collect(ctx, now)
	var entries []model.Candidate
	if err = db.Find(&entries).Error; err != nil {
		log.Fatal(err)
	}
	for _, c := range entries {
		fmt.Fprintf(os.Stderr, "%s %s (%d images)\n", c.Document.URL, c.Title, len(c.Document.Images))
	}
	if *extract {
		if err = p.Publish(ctx, now); err != nil {
			log.Fatal(err)
		}
		if *agent {
			// 与服务端共用短轮询和结果校验；每次只打印新增事件。
			seen := map[string]int{}
			for {
				if err = p.SyncTasks(ctx); err != nil {
					log.Fatal(err)
				}
				var tasks []model.AgentTask
				if err = db.Omit("Payload").Find(&tasks).Error; err != nil {
					log.Fatal(err)
				}
				pending := false
				for _, t := range tasks {
					for _, e := range t.Events[seen[t.ID]:] {
						log.Print(t.ID, " ", e.Step, " ", e.Tool, " ", e.Host, " ", e.Error)
					}
					seen[t.ID] = len(t.Events)
					pending = pending || !t.Ack
					if t.Ack && t.State != "succeeded" && t.State != "partial" {
						log.Fatal(t.State, " ", t.Error)
					}
				}
				if !pending {
					break
				}
				select {
				case <-ctx.Done():
					log.Fatal(ctx.Err())
				case <-time.After(2 * time.Second):
				}
			}
		}
	}
	var progress model.SourceProgress
	if err = db.First(&progress).Error; err != nil || progress.Failures != 0 {
		log.Fatal("collection failed")
	}
	rows, total, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 50}, now)
	if err != nil {
		log.Fatal(err)
	}
	for _, row := range rows {
		for _, e := range row.Sources {
			if len(e.Path) > 0 {
				fmt.Fprintln(os.Stderr, "path:", strings.Join(append(e.Path, e.URL), " -> "))
			}
		}
	}
	var pending int64
	if err = db.Model(&model.Candidate{}).Where("processed_hash <> hash").Count(&pending).Error; err != nil {
		log.Fatal(err)
	}
	if err = json.NewEncoder(os.Stdout).Encode(map[string]any{"candidates": len(entries), "pending": pending, "calls": progress.Calls, "tokens": progress.Tokens, "total": total, "activities": rows}); err != nil {
		log.Fatal(err)
	}
}
