package test

import (
	"VPSBenchmarkBackend/internal/report/parser"
	"encoding/json"
	"os"
	"testing"
)

func TestMainParser(t *testing.T) {
	data, err := os.ReadFile("testdata/report_example.html")
	if err != nil {
		t.Fatalf("Failed to read test data: %v", err)
	}
	html := string(data)
	result := parser.MainParser(html)
	if result.Title != "1元每月抽奖鸡，钨云美国纽约IPV6 LXC容器云评测" || result.Time != "2026-01-21 20:37:56" {
		t.Errorf("unexpected report metadata: title=%q time=%q", result.Title, result.Time)
	}
	if len(result.SpdTest) != 3 {
		str, _ := json.MarshalIndent(result.SpdTest, "", "  ")
		t.Errorf("Expected Speedtest results, got: %s", str)
	}
	if result.ECS == nil {
		t.Errorf("Expected ECS result, got nil")
	}
	if result.Media == nil {
		t.Errorf("Expected Media result, got nil")
	}
	if len(result.BestTrace) == 0 {
		t.Errorf("Expected BestTrace results, got none")
	}
	if result.Itdog == nil {
		t.Errorf("Expected Itdog result, got nil")
	}
	if result.Disk == nil {
		t.Errorf("Expected Disk result, got nil")
	}
	if result.IPQuality == nil {
		t.Errorf("Expected IPQuality result, got nil")
	}
}

func TestMainParserWithOnlyMetadata(t *testing.T) {
	result := parser.MainParser(`<meta name="title" content="上海 &amp; 东京"><meta name="link" content="/report/123">`)
	if result.Title != "上海 & 东京" || result.Link != "/report/123" {
		t.Fatalf("unexpected report metadata: title=%q link=%q", result.Title, result.Link)
	}
	if len(result.SpdTest) != 0 || result.ECS != nil || result.Media != nil || len(result.BestTrace) != 0 ||
		result.Itdog != nil || result.Disk != nil || result.IPQuality != nil {
		t.Errorf("report without benchmark sections returned benchmark data: %+v", result)
	}
}
