package service

import (
	"errors"
	"net/http"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
)

var errModelUnavailable = errors.New("Deals agent unavailable")

// extractedOffer 模型提出的待校验报价，不能直接写入活动表。
type extractedOffer struct {
	model.OfferTerms                 // 套餐及结算条款
	CampaignID       uint            `json:"campaign_id"`       // 查询命中的活动
	OfferID          uint            `json:"offer_id"`          // 查询命中的套餐
	Revision         uint            `json:"campaign_revision"` // 执行器从 MCP 读取的修订号
	Unchanged        bool            `json:"unchanged"`         // 相同条款只补充证据
	target           *model.Campaign // 当前事务校验过的活动，不能由模型指定业务键
	Campaign         string          `json:"campaign"`      // 模型识别的活动名
	Edition          string          `json:"edition"`       // 活动期次
	OfficialURL      string          `json:"official_url"`  // 原文中出现的商家官网地址
	AffiliateURL     string          `json:"affiliate_url"` // 模型根据商家规则生成的推广地址
	Image            int             `json:"image"`         // 支撑结论的图片编号
	Merchant         string          `json:"merchant"`      // 商家名称
	ExpiresAt        string          `json:"expires_at"`    // 明确的截止时间
	Availability     string          `json:"availability"`  // 当前库存或失效状态
	EvidenceURL      string          `json:"evidence_url"`         // 引用的证据地址
	EvidenceID       string          `json:"evidence_id"`          // 同一地址下精确引用的快照
	Quote            string          `json:"quote"`                // 支撑结论的原文摘录
	CheckURLs        []string        `json:"check_urls,omitempty"` // 复查指纹监控链接
}

// taskClient 只访问指定内网服务的客户端。
type taskClient struct {
	endpoint string       // 内网接口前缀
	token    string       // 服务间鉴权令牌
	client   *http.Client // 访问服务的客户端
}

/*
newTaskClient
@Description 创建不跟随重定向的内网客户端，避免令牌随跳转发送。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param baseURL string 内网服务根地址
@Param token string 内部服务令牌
@Return client taskClient 内网服务客户端
*/
func newTaskClient(baseURL, token string) taskClient {
	return taskClient{
		endpoint: strings.TrimRight(baseURL, "/") + "/internal/deals/tasks",
		token:    strings.TrimSpace(token),
		client: &http.Client{
			// 内部任务协议不需要跳转，拒绝将带令牌或原始候选的请求转发到其他地址。
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}
