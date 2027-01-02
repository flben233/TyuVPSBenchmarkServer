package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"VPSBenchmarkBackend/internal/deals/model"
	"github.com/PuerkitoBio/goquery"
)

const (
	maxCheckURLs          = 5
	minMainTextRunes      = 100
	minFingerprintRunes   = 80
	couponAIReviewMaxAge  = 48 * time.Hour
	defaultAIReviewMaxAge = 7 * 24 * time.Hour
)

/*
CleanHTMLForFingerprint
@Description 通用 W3C HTML 清洗：剔除非可见节点，优先提取 main/article 区域并规范化空白，过滤反爬空壳页。
@Create Antigravity 2027-01-02
@Param data []byte 原始 HTML 响应字节
@Return cleaned string 规范化后的可见正文
@Return ok bool 是否具备足够的有效正文用于指纹比对
*/
func CleanHTMLForFingerprint(data []byte) (string, bool) {
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(data))
	if err != nil {
		return "", false
	}
	// 移除所有非可见/噪声节点，忽略 hidden input、内联脚本、CSRF token 与动态属性值。
	doc.Find("script, style, noscript, svg, iframe, template").Remove()
	var text string
	// 优先读取语义主内容区，避开页头/侧栏/页脚中的随机推荐或访客计数。
	for _, selector := range []string{"main", "article"} {
		if sel := doc.Find(selector); sel.Length() > 0 {
			candidate := selectionText(sel)
			if utf8.RuneCountInString(candidate) >= minMainTextRunes {
				text = candidate
				break
			}
		}
	}
	if text == "" {
		body := doc.Find("body")
		if body.Length() > 0 {
			text = selectionText(body)
		} else {
			text = selectionText(doc.Selection)
		}
	}
	// 正文过短通常是空白页、JS 挑战页或反爬拦截页，回退给 AI 核验。
	if utf8.RuneCountInString(text) < minFingerprintRunes {
		return "", false
	}
	return text, true
}

/*
selectionText
@Description 按节点边界提取可见文字并折叠空白，消除相邻标签间换行与缩进差异。
@Create Antigravity 2027-01-02
@Param sel *goquery.Selection 目标 HTML 选区
@Return text string 规范化后的纯文本
*/
func selectionText(sel *goquery.Selection) string {
	var out strings.Builder
	for _, node := range sel.Nodes {
		writeText(&out, node)
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

/*
sanitizeCheckURLs
@Description 校验并规范化复查监控链接：仅保留公开 HTTPS 地址，排除共享跳板与社区论坛域名，去重排序并限制数量。
@Create Antigravity 2027-01-02
@Param urls []string 模型返回的候选监控链接
@Param communityHosts []string 社区/论坛来源域名，禁止作为监控链接
@Return clean []string 校验后的监控链接列表
*/
func sanitizeCheckURLs(urls []string, communityHosts []string) []string {
	var clean []string
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		u, ok := publicURL(raw)
		if !ok {
			continue
		}
		host := u.Hostname()
		// 排除短链/共享站点和社区论坛域，避免用静态论坛帖替代真实商品页。
		if sharedHost(host) || sameSite(communityHosts, host) {
			continue
		}
		normalized := u.String()
		if slices.Contains(clean, normalized) {
			continue
		}
		clean = append(clean, normalized)
		if len(clean) >= maxCheckURLs {
			break
		}
	}
	slices.Sort(clean)
	return clean
}

/*
communityHosts
@Description 收集所有非官网、非人工来源的采集域名，用于禁止社区帖进入 check_urls。
@Create Antigravity 2027-01-02
@Return hosts []string 社区来源域名列表
*/
func (p *Pipeline) communityHosts() []string {
	var hosts []string
	for _, s := range p.feeds {
		if s.Kind == "page" || s.Kind == "manual" {
			continue
		}
		hosts = append(hosts, s.allowedHosts()...)
	}
	return hosts
}

/*
fetchFingerprint
@Description 并发抓取一组监控链接并计算通用可见文本的 SHA-256 指纹；任一链接抓取失败或正文过短则返回 false。
@Create Antigravity 2027-01-02
@Param ctx context.Context 调度上下文
@Param urls []string 已排序校验的监控链接
@Return hash string 组合内容的 SHA-256 十六进制摘要
@Return ok bool 全部链接是否成功获取有效指纹
*/
func (p *Pipeline) fetchFingerprint(ctx context.Context, urls []string) (string, bool) {
	if len(urls) == 0 {
		return "", false
	}
	// 为单场活动的指纹抓取设置独立短超时，避免慢站拖垮整轮复查调度。
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sorted := append([]string(nil), urls...)
	slices.Sort(sorted)
	parts := make([]string, len(sorted))
	okAll := true
	var mu sync.Mutex
	var wg sync.WaitGroup
	for idx, raw := range sorted {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			data, _, err := p.collector.fetchPublic(fetchCtx, target)
			if err != nil {
				mu.Lock()
				okAll = false
				mu.Unlock()
				return
			}
			cleaned, valid := CleanHTMLForFingerprint(data)
			if !valid {
				mu.Lock()
				okAll = false
				mu.Unlock()
				return
			}
			parts[i] = cleaned
		}(idx, raw)
	}
	wg.Wait()
	if !okAll {
		return "", false
	}
	h := sha256.New()
	for i, target := range sorted {
		h.Write([]byte(target))
		h.Write([]byte{'\n'})
		h.Write([]byte(parts[i]))
		h.Write([]byte{'\x00'})
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

/*
canFingerprintBypass
@Description 判断活动是否满足代码指纹复查跳过的全部前置条件（含兜底 AI 复查窗口）。
@Create Antigravity 2027-01-02
@Param c model.Campaign 当前活动
@Param options []model.Offer 活动下属套餐
@Param now time.Time 当前调度时间
@Return ok bool 是否允许尝试指纹跳过
*/
func canFingerprintBypass(c model.Campaign, options []model.Offer, now time.Time) bool {
	// 仅对活跃或售罄状态且已建立基准指纹和 AI 核验时间的活动启用指纹跳过。
	if (c.State != model.Active && c.State != model.Stock) || len(c.CheckURLs) == 0 || c.ReviewHash == "" || c.LastAIReview == nil {
		return false
	}
	// 含优惠码的活动因码本身可能失效而商品页未变，缩短 AI 兜底周期至 48 小时；其余活动 7 天。
	maxAge := defaultAIReviewMaxAge
	for _, o := range options {
		if strings.TrimSpace(o.Terms.Coupon) != "" {
			maxAge = couponAIReviewMaxAge
			break
		}
	}
	return now.Sub(*c.LastAIReview) < maxAge
}

/*
refreshCheckHashes
@Description 在事务外为刚写入或更新 CheckURLs 的活动计算并保存基准内容指纹。
@Create Antigravity 2027-01-02
@Param ctx context.Context 调度上下文
@Param ids []uint 需刷新指纹的活动 ID
@Param keys []string 需刷新指纹的活动业务键
*/
func (p *Pipeline) refreshCheckHashes(ctx context.Context, ids []uint, keys []string) {
	if len(ids) == 0 && len(keys) == 0 {
		return
	}
	campaigns, err := p.store.CampaignsForHash(ctx, ids, keys)
	if err != nil || len(campaigns) == 0 {
		return
	}
	for _, c := range campaigns {
		if len(c.CheckURLs) == 0 {
			continue
		}
		if hash, ok := p.fetchFingerprint(ctx, c.CheckURLs); ok {
			_ = p.store.SetReviewHash(ctx, c.ID, c.Revision, hash)
		}
	}
}
