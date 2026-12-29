package test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	authmodel "VPSBenchmarkBackend/internal/auth/model"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

/*
TestDealsMerchantImport
@Description 验证 merchants.json 的鉴权、严格校验、新增与局部更新、事务回滚、来源冲突和导出回导。
@Create OpenCode 2026-12-29
@Param t *testing.T 测试上下文
*/
func TestDealsMerchantImport(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"jwtSecret":"test-only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.Load(cfg); err != nil {
		t.Fatal(err)
	}
	if err := common.InitDB(filepath.Join(dir, "merchants.db")); err != nil {
		t.Fatal(err)
	}
	db := common.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err = db.Create(&[]authmodel.User{{ID: 11, GroupID: 1}, {ID: 22, GroupID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	common.InitRouter("/api", router)
	serve := func(user int64, req *http.Request, want int) string {
		t.Helper()
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"github_id": user}).SignedString([]byte(config.Get().JwtSecret))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s expected %d got %d: %s", req.Method, req.URL.Path, want, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	upload := func(path, filename, content string) *http.Request {
		t.Helper()
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		f, err := w.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(f, content); err != nil {
			t.Fatal(err)
		}
		if err = w.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", path, &body)
		req.Header.Set("Content-Type", w.FormDataContentType())
		return req
	}
	const merchantsEndpoint = "/api/admin/deals/merchants"
	callImport := func(content string, want int) string {
		t.Helper()
		return serve(22, upload(merchantsEndpoint, "merchants.json", content), want)
	}
	exportFile := func() (service.MerchantFile, []byte) {
		t.Helper()
		body := serve(22, httptest.NewRequest("GET", merchantsEndpoint, nil), 200)
		var file service.MerchantFile
		if err := json.Unmarshal([]byte(body), &file); err != nil {
			t.Fatal(err)
		}
		return file, []byte(body)
	}
	auditCount := func() int64 {
		t.Helper()
		var count int64
		if err := db.Model(&model.Audit{}).Where("target = ?", "merchants.json").Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}

	// 管理员权限、上传大小和空导出。
	serve(11, httptest.NewRequest("GET", merchantsEndpoint, nil), 403)
	serve(11, upload(merchantsEndpoint, "merchants.json", `{"merchants":[]}`), 403)
	empty, rawEmpty := exportFile()
	if len(empty.Merchants) != 0 || !bytes.Contains(rawEmpty, []byte(`"merchants": []`)) {
		t.Fatalf("unexpected empty merchants export: %s", rawEmpty)
	}
	callImport(`{"merchants":[]}`, 200)
	if auditCount() != 0 {
		t.Fatal("empty import wrote audit")
	}
	callImport(strings.Repeat(" ", 1<<20+1), 413)
	for _, bad := range []string{
		`{}`,
		`{"merchants":null}`,
		`{"merchants":{}}`,
		`{"merchants":[],"extra":1}`,
		`{"merchants":[]} {}`,
		`{"merchants":[null]}`,
		`{"merchants":[{"name":"NoHost"}]}`,
		`{"merchants":[{"host":"new.test"}]}`,
		`{"merchants":[{"name":"X","host":"https://x.test"}]}`,
		`{"merchants":[{"name":"X","host":"x.test","aliases":[]}]}`,
		`{"merchants":[{"name":"X","host":"x.test","hosts":null}]}`,
		`{"merchants":[{"name":"X","host":"x.test","hosts":["bad host"]}]}`,
		`{"merchants":[{"name":"X","host":"x.test","affiliate":{"url":"http://x.test/aff","rule":"r"}}]}`,
		`{"merchants":[{"name":"X","host":"x.test","affiliate":{"url":"https://x.test/aff","rule":" "}}]}`,
		`{"merchants":[{"name":"X","host":"x.test","affiliate":{"url":"https://x.test/aff","rule":"r","extra":1}}]}`,
		`{"merchants":[{"name":"X","host":"x.test"},{"name":"Y","host":"x.test"}]}`,
		`{"merchants":[{"name":"A","host":"a.test","hosts":["shared.test"]},{"name":"B","host":"shared.test"}]}`,
	} {
		callImport(bad, 400)
	}
	if _, raw := exportFile(); !bytes.Equal(raw, rawEmpty) || auditCount() != 0 {
		t.Fatalf("invalid import changed state: %s", raw)
	}

	// 新建商家：规范化域名，保留 AFF，自动生成的 ID 以注册域为准。
	const initial = `{"merchants":[` +
		`{"name":"Alpha Cloud","host":"ALPHA.TEST","hosts":["billing.alpha.test","CDN.ALPHA.TEST"],"affiliate":{"url":"https://alpha.test/aff/raw","rule":"在商品链接追加 aff=ours，保留套餐与地区。"}},` +
		`{"name":"Beta Cloud","host":"www.beta.test"}]}`
	callImport(initial, 200)
	var alpha, beta model.Vendor
	if err := db.Where("id = ?", "auto:alpha.test").First(&alpha).Error; err != nil {
		t.Fatal(err)
	}
	if alpha.Name != "Alpha Cloud" || alpha.Host != "alpha.test" || !alpha.Manual || !alpha.Managed || alpha.Disabled ||
		!slices.Equal(alpha.Hosts, []string{"billing.alpha.test", "cdn.alpha.test"}) ||
		alpha.Affiliate == nil || alpha.Affiliate.URL != "https://alpha.test/aff/raw" {
		t.Fatalf("unexpected imported alpha: %+v", alpha)
	}
	if err := db.Where("id = ?", "auto:beta.test").First(&beta).Error; err != nil {
		t.Fatal(err)
	}
	if beta.Name != "Beta Cloud" || beta.Host != "www.beta.test" || len(beta.Hosts) != 0 || beta.Affiliate != nil || !beta.Manual || !beta.Managed {
		t.Fatalf("unexpected imported beta: %+v", beta)
	}
	overview, err := service.AdminOverview(context.Background())
	if err != nil || len(overview.Merchants) != 2 {
		t.Fatalf("imported merchants missing from overview: %+v %v", overview, err)
	}
	if auditCount() != 1 {
		t.Fatalf("expected one import audit, got %d", auditCount())
	}
	exported, rawExport := exportFile()
	if len(exported.Merchants) != 2 || exported.Merchants[0].Host != "alpha.test" || exported.Merchants[1].Host != "www.beta.test" ||
		exported.Merchants[1].Affiliate != nil || !slices.Equal(exported.Merchants[0].Hosts, []string{"billing.alpha.test", "cdn.alpha.test"}) {
		t.Fatalf("unexpected export after create: %s", rawExport)
	}
	var rawMerchants struct {
		Merchants []map[string]json.RawMessage `json:"merchants"`
	}
	if err := json.Unmarshal(rawExport, &rawMerchants); err != nil || len(rawMerchants.Merchants) != 2 {
		t.Fatal(err)
	}
	if string(rawMerchants.Merchants[1]["hosts"]) != "[]" || string(rawMerchants.Merchants[1]["affiliate"]) != "null" {
		t.Fatalf("empty hosts or affiliate not explicit in export: %s", rawExport)
	}

	// 预置自动发现商家、禁用状态、其他资料和活动历史；同站子域按注册域匹配并复用 ID。
	now := time.Now().UTC()
	gamma := model.Vendor{
		ID: "auto:gamma.test", Name: "Old Gamma", Host: "shop.gamma.test", Hosts: []string{"old.gamma.test"},
		Discovered: []string{"shop.gamma.test", "new.gamma.test", "keep.gamma.test"}, Aliases: []string{"GammaAlias"},
		ForumAccounts: map[string][]string{"let": {"Official"}}, Affiliate: &model.AffiliateRule{URL: "https://gamma.test/aff", Rule: "保留原规则"},
		ProductParams: []string{"pid"}, PublicParams: []string{"term"}, Disabled: true,
	}
	if err = db.Create(&gamma).Error; err != nil {
		t.Fatal(err)
	}
	campaign := model.Campaign{Key: "gamma-sale", MerchantID: gamma.ID, Merchant: gamma.Name, Title: "Gamma Sale", State: model.Active, FirstSeen: now, Changed: now, Confirmed: now}
	if err = db.Create(&campaign).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&model.Vendor{ID: "auto:other.test", Name: "Other", Host: "other.test"}).Error; err != nil {
		t.Fatal(err)
	}

	// 只出现 host 和 hosts：保留名称与 AFF，替换附加域名并把新确认同站域名记入附加域名。
	const gammaPatch = `{"merchants":[{"host":"gamma.test","hosts":["new.gamma.test"]}]}`
	callImport(gammaPatch, 200)
	if err = db.First(&gamma, "id = ?", "auto:gamma.test").Error; err != nil {
		t.Fatal(err)
	}
	if gamma.Name != "Old Gamma" || gamma.Host != "shop.gamma.test" || !gamma.Manual || !gamma.Managed || !gamma.Disabled ||
		!slices.Equal(gamma.Hosts, []string{"new.gamma.test", "gamma.test"}) || !slices.Equal(gamma.Discovered, []string{"keep.gamma.test"}) ||
		!slices.Equal(gamma.Aliases, []string{"GammaAlias"}) || !slices.Equal(gamma.ForumAccounts["let"], []string{"Official"}) ||
		!slices.Equal(gamma.ProductParams, []string{"pid"}) || !slices.Equal(gamma.PublicParams, []string{"term"}) ||
		gamma.Affiliate == nil || gamma.Affiliate.Rule != "保留原规则" {
		t.Fatalf("unexpected patched gamma: %+v", gamma)
	}
	if err = db.First(&campaign, campaign.ID).Error; err != nil {
		t.Fatal(err)
	}
	if campaign.Merchant != "Old Gamma" || campaign.Revision != 1 || auditCount() != 2 {
		t.Fatalf("campaign or audit not updated: %+v audits=%d", campaign, auditCount())
	}

	// 相同内容重复导入必须无操作，不推进活动修订号也不重复写审计。
	callImport(gammaPatch, 200)
	if err = db.First(&campaign, campaign.ID).Error; err != nil {
		t.Fatal(err)
	}
	if campaign.Revision != 1 || auditCount() != 2 {
		t.Fatalf("idempotent import changed revision or audit: %+v audits=%d", campaign, auditCount())
	}

	// 后再声明 host 对应字段：更新名称、清空附加域名并关闭 AFF，其余资料继续保留。
	callImport(`{"merchants":[{"host":"shop.gamma.test","name":"New Gamma","hosts":[],"affiliate":null}]}`, 200)
	if err = db.First(&gamma, "id = ?", "auto:gamma.test").Error; err != nil {
		t.Fatal(err)
	}
	if gamma.Name != "New Gamma" || len(gamma.Hosts) != 0 || gamma.Affiliate != nil || !gamma.Disabled ||
		!slices.Equal(gamma.Aliases, []string{"GammaAlias"}) || !slices.Equal(gamma.ProductParams, []string{"pid"}) {
		t.Fatalf("explicit clear failed: %+v", gamma)
	}
	if err = db.First(&campaign, campaign.ID).Error; err != nil {
		t.Fatal(err)
	}
	if campaign.Merchant != "New Gamma" || campaign.Revision != 2 || auditCount() != 3 {
		t.Fatalf("name update not propagated: %+v audits=%d", campaign, auditCount())
	}

	// 第二条占用其他商家域名时，第一条名称修改必须整体回滚。
	beforeAudit := auditCount()
	callImport(`{"merchants":[{"host":"alpha.test","name":"Should Rollback"},{"name":"Clash","host":"clash.test","hosts":["other.test"]}]}`, 400)
	if err = db.First(&alpha, "id = ?", "auto:alpha.test").Error; err != nil {
		t.Fatal(err)
	}
	if alpha.Name != "Alpha Cloud" || auditCount() != beforeAudit {
		t.Fatalf("partial import was persisted: %+v audits=%d", alpha, auditCount())
	}

	// 来源授权域名不能被新商家占用，校验失败时也不能创建商家。
	serve(22, upload("/api/admin/deals/sources", "sources.json",
		`{"sources":[{"id":"source-a","name":"Source A","kind":"page","url":"https://source.test/","hosts":["authorized.test"],"workflow":"1. 核对官网。"}]}`), 200)
	beforeAudit = auditCount()
	callImport(`{"merchants":[{"name":"Conflict","host":"authorized.test"}]}`, 400)
	var conflicts int64
	if err = db.Model(&model.Vendor{}).Where("host = ?", "authorized.test").Count(&conflicts).Error; err != nil || conflicts != 0 || auditCount() != beforeAudit {
		t.Fatalf("source-authorized host was claimed: %d %v audits=%d", conflicts, err, auditCount())
	}

	// 导出只含人工确认商家，自动发现的来源与未确认商家不出现；完整导出可直接回导。
	exported, rawExport = exportFile()
	if len(exported.Merchants) != 3 || exported.Merchants[0].Host != "alpha.test" || exported.Merchants[1].Host != "shop.gamma.test" || exported.Merchants[2].Host != "www.beta.test" {
		t.Fatalf("unexpected filtered export: %s", rawExport)
	}
	if exported.Merchants[1].Name != "New Gamma" || len(exported.Merchants[1].Hosts) != 0 || exported.Merchants[1].Affiliate != nil {
		t.Fatalf("unexpected gamma export: %+v", exported.Merchants[1])
	}
	beforeAudit = auditCount()
	callImport(string(rawExport), 200)
	if auditCount() != beforeAudit {
		t.Fatalf("round-trip import wrote audit: %d -> %d", beforeAudit, auditCount())
	}
	// 重新初始化后仍能导出相同内容，确认导入结果已持久化到 SQLite。
	if err = service.InitializeDeals(""); err != nil {
		t.Fatal(err)
	}
	if _, rawReload := exportFile(); !bytes.Equal(rawReload, rawExport) {
		t.Fatalf("reloaded export mismatch: %s", rawReload)
	}
}
