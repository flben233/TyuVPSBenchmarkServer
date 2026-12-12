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

type extractedOffer struct {
	model.OfferTerms
	Campaign        string `json:"campaign"`
	Edition         string `json:"edition"`
	OfficialURL     string `json:"official_url"`
	PublicPromotion bool   `json:"public_promotion"`
	Image           int    `json:"image"`
	Merchant        string `json:"merchant"`
	ExpiresAt       string `json:"expires_at"`
	Availability    string `json:"availability"`
	EvidenceURL     string `json:"evidence_url"`
	Quote           string `json:"quote"`
}

type extractionRequest struct {
	Workflow          string           `json:"workflow"`
	Views             []string         `json:"views,omitempty"`
	AsOf              time.Time        `json:"as_of"`
	Documents         []model.Document `json:"documents"`
	VerificationLinks []string         `json:"verification_links"`
	MerchantHint      string           `json:"merchant_hint"`
}

type extraction struct {
	Render      string           `json:"render"`
	Offers      []extractedOffer `json:"offers"`
	VerifyLinks []string         `json:"verify_links"`
}

type extractor struct {
	endpoint string
	token    string
	client   *http.Client
}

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
