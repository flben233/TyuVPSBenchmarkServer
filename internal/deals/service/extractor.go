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
	Merchant     string `json:"merchant"`
	ExpiresAt    string `json:"expires_at"`
	Availability string `json:"availability"`
	EvidenceURL  string `json:"evidence_url"`
	Quote        string `json:"quote"`
}

type extractionRequest struct {
	AsOf              time.Time        `json:"as_of"`
	Documents         []model.Document `json:"documents"`
	VerificationLinks []string         `json:"verification_links"`
	MerchantHint      string           `json:"merchant_hint"`
}

type extraction struct {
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
		endpoint: strings.TrimRight(baseURL, "/") + "/internal/deals/extract",
		token:    strings.TrimSpace(token),
		client: &http.Client{
			Timeout: 55 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (e extractor) extract(ctx context.Context, input extractionRequest) (extraction, error) {
	if e.token == "" || !strings.HasPrefix(e.endpoint, "http") {
		return extraction{}, errModelUnavailable
	}
	body, err := json.Marshal(input)
	if err != nil {
		return extraction{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return extraction{}, errModelUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := e.client.Do(req)
	if err != nil {
		return extraction{}, errModelUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var output extraction
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&output); err != nil {
			return extraction{}, fmt.Errorf("invalid extraction response: %w", err)
		}
		return output, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable:
		return extraction{}, fmt.Errorf("%w: HTTP %d", errModelUnavailable, resp.StatusCode)
	default:
		return extraction{}, fmt.Errorf("extractor HTTP %d", resp.StatusCode)
	}
}
