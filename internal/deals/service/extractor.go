package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
)

var errModelUnavailable = errors.New("Deals model unavailable")

// extractedOffer 模型提出的待校验报价，不能直接写入活动表。
type extractedOffer struct {
	model.OfferTerms        // 套餐及结算条款
	Campaign         string `json:"campaign"`         // 模型识别的活动名
	Edition          string `json:"edition"`          // 活动期次
	OfficialURL      string `json:"official_url"`     // 原文中出现的商家官网地址
	PublicPromotion  bool   `json:"public_promotion"` // 是否有证据表明活动面向公众
	Image            int    `json:"image"`            // 支撑结论的图片编号
	Merchant         string `json:"merchant"`         // 商家名称
	ExpiresAt        string `json:"expires_at"`       // 明确的截止时间
	Availability     string `json:"availability"`     // 当前库存或失效状态
	EvidenceURL      string `json:"evidence_url"`     // 引用的证据地址
	Quote            string `json:"quote"`            // 支撑结论的原文摘录
}

// extractionRequest 单轮提取允许使用的证据和工具范围。
type extractionRequest struct {
	Workflow          string           `json:"workflow"`           // 运营者维护的短提示词
	Views             []string         `json:"views,omitempty"`    // 本轮可选视图名
	AsOf              time.Time        `json:"as_of"`              // 核验相对日期和时效的基准时间
	Documents         []model.Document `json:"documents"`          // 已采集的证据快照
	VerificationLinks []string         `json:"verification_links"` // 本轮允许跟进的链接
	MerchantHint      string           `json:"merchant_hint"`      // 已知商家提示
}

// extraction 模型返回的报价及下一轮核验请求。
type extraction struct {
	Render      string           `json:"render"`       // 请求渲染的视图名
	Offers      []extractedOffer `json:"offers"`       // 待校验的报价草稿
	VerifyLinks []string         `json:"verify_links"` // 模型选择的下一跳链接
}

// extractor 只访问指定内网服务的客户端。
type extractor struct {
	endpoint string       // 内网接口前缀
	token    string       // 服务间鉴权令牌
	client   *http.Client // 访问服务的客户端
}

/*
newExtractor
@Description 创建不跟随重定向的内网客户端，避免令牌随跳转发送。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param baseURL string 内网服务根地址
@Param token string 内部服务令牌
@Return client extractor 内网服务客户端
*/
func newExtractor(baseURL, token string) extractor {
	return extractor{
		endpoint: strings.TrimRight(baseURL, "/") + "/internal/deals/",
		token:    strings.TrimSpace(token),
		client: &http.Client{
			Timeout: 110 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

/*
call
@Description 发送带内部令牌的请求并解析受大小限制的 JSON 响应。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param action string 调用的操作名称
@Param input any 请求载荷
@Param output any 用于接收解码结果的指针
@Return tokens int 模型返回的 token 用量
@Return err error 失败原因，成功为 nil
*/
func (e extractor) call(ctx context.Context, action string, input, output any) (int, error) {
	if e.token == "" || !strings.HasPrefix(e.endpoint, "http") {
		return 0, errModelUnavailable
	}
	body, err := json.Marshal(input)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint+action, bytes.NewReader(body))
	if err != nil {
		return 0, errModelUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, errModelUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(output); err != nil {
			return 0, fmt.Errorf("invalid extraction response: %w", err)
		}
		var usage int
		fmt.Sscan(resp.Header.Get("X-Deals-Tokens"), &usage)
		return usage, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable:
		return 0, fmt.Errorf("%w: HTTP %d", errModelUnavailable, resp.StatusCode)
	default:
		return 0, fmt.Errorf("extractor HTTP %d", resp.StatusCode)
	}
}
