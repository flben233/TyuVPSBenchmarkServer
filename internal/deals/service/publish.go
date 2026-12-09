package service

import (
	"context"
	"errors"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
)

// ProcessDaily opens one publish batch per local date at or after 09:00.
// The stored cutoff makes retries and restarts continue the same batch.
func (p *Pipeline) ProcessDaily(ctx context.Context, now time.Time) error {
	batch, err := p.store.GetLatestBatch(ctx)
	if err != nil {
		return err
	}
	local := now.In(shanghai)
	day := local.Format(time.DateOnly)
	if local.Hour() >= 9 && day != batch.Day {
		cutoff := now.UTC().Truncate(time.Minute).Add(time.Minute)
		batch, err = p.store.OpenBatch(ctx, model.PublishBatch{Day: day, Cutoff: cutoff})
		if err != nil {
			return err
		}
	}
	if batch.Cutoff.IsZero() {
		return nil
	}
	pending, err := p.store.ListPendingCandidates(ctx, batch.Cutoff, now, 12)
	if err != nil {
		return err
	}
	for _, candidate := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		source, configured := p.sourceByID[candidate.SourceID]
		if !configured {
			if err := p.store.Publish(ctx, candidate, nil); err != nil {
				return err
			}
			continue
		}
		items, err := p.extractCandidate(ctx, source, candidate, now.UTC())
		if err == nil {
			if err := p.store.Publish(ctx, candidate, items); err != nil {
				return err
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := p.store.ScheduleRetry(ctx, candidate, now.UTC().Add(15*time.Minute)); err != nil {
			return err
		}
		if errors.Is(err, errModelUnavailable) {
			return err
		}
		log.Printf("deals extract %s: %v", source.ID, err)
	}
	return nil
}

func (p *Pipeline) extractCandidate(ctx context.Context, source Source, candidate model.Candidate, now time.Time) ([]model.OfferWithEvidence, error) {
	document := candidate.Document
	if document.Links == nil {
		document.Links = []string{}
	}
	if !candidate.PublishedAt.IsZero() {
		published := candidate.PublishedAt.UTC()
		document.PublishedAt = &published
	}
	request := extractionRequest{
		AsOf:              now.UTC(),
		Documents:         []model.Document{document},
		MerchantHint:      p.merchantByID[source.Merchant].Name,
		VerificationLinks: make([]string, 0),
	}
	if !document.Official {
		for _, link := range document.Links {
			parsed, valid := publicURL(link)
			if valid && p.merchantHost[parsed.Hostname()].ID != "" && verificationPage(parsed) {
				request.VerificationLinks = append(request.VerificationLinks, link)
			}
		}
	}
	output, err := p.extractor.extract(ctx, request)
	if err != nil {
		return nil, err
	}
	results := p.acceptOffers(source, candidate, request.Documents, output.Offers, now)
	for _, requested := range output.VerifyLinks[:min(2, len(output.VerifyLinks))] {
		link := observedLink(request.VerificationLinks, requested)
		parsed, valid := publicURL(link)
		if !valid || slices.ContainsFunc(request.Documents, func(doc model.Document) bool { return doc.URL == link }) {
			continue
		}
		merchant := p.merchantHost[parsed.Hostname()]
		official, err := p.collector.article(ctx, link, "", merchant.Hosts, "")
		if err != nil || official.Text == "" {
			continue
		}
		official.Official = true
		request.Documents = append(request.Documents, official)
	}
	if len(request.Documents) == 1 {
		return results, nil
	}
	request.VerificationLinks = []string{}
	verified, err := p.extractor.extract(ctx, request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Printf("deals verify %s: %v", source.ID, err)
		return results, nil
	}
	for _, item := range p.acceptOffers(source, candidate, request.Documents, verified.Offers, now) {
		matches := len(results) == 0 || slices.ContainsFunc(results, func(original model.OfferWithEvidence) bool {
			return (original.Record.Key == item.Record.Key || original.Record.PlanKey == item.Record.PlanKey) &&
				original.Record.Terms.Price == item.Record.Terms.Price
		})
		if matches && item.Evidence.Kind == "website" && item.Record.VerifiedAt != nil {
			results = append(results, item)
		}
	}
	return results, nil
}

func observedLink(links []string, requested string) string {
	target := canonicalURL(requested)
	if target == "" {
		return ""
	}
	for _, link := range links {
		if canonicalURL(link) == target {
			return link
		}
	}
	return ""
}

var (
	moneyPattern = regexp.MustCompile(`[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?`)
	currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)
	soldOutText  = regexp.MustCompile(`(?i)(sold[\s-]+out|out of stock|0 in stock|售罄|缺货|库存[：: ]*0)`)
)

func (p *Pipeline) acceptOffers(source Source, candidate model.Candidate, documents []model.Document, offers []extractedOffer, now time.Time) []model.OfferWithEvidence {
	results := make([]model.OfferWithEvidence, 0, len(offers))
	for _, draft := range offers {
		index := slices.IndexFunc(documents, func(doc model.Document) bool { return doc.URL == draft.EvidenceURL })
		if index < 0 || strings.TrimSpace(draft.Plan) == "" {
			continue
		}
		document := documents[index]
		quote := strings.Join(strings.Fields(draft.Quote), " ")
		text := strings.Join(strings.Fields(document.Text), " ")
		if quote == "" || !strings.Contains(text, quote) ||
			(draft.Coupon != "" && !strings.Contains(text, draft.Coupon)) {
			continue
		}
		if draft.Price != "" && !containsPrice(quote, draft.Price) {
			if !model.IsInactive(draft.Availability) {
				continue
			}
			draft.Price = ""
		}
		if draft.RenewalPrice != "" && !containsPrice(text, draft.RenewalPrice) {
			draft.RenewalPrice, draft.RenewalCurrency, draft.RenewalMonths = "", "", nil
		}
		merchant, kind := p.identifyMerchant(source, candidate.Author, document, draft.Merchant)
		if merchant.Name == "" || (draft.Price == "" && !model.IsInactive(draft.Availability)) {
			continue
		}
		draft.PurchaseURL = findPurchaseURL(draft.PurchaseURL, documents)
		if draft.Availability == "sold_out" && !soldOutText.MatchString(quote) {
			continue
		}
		completeTerms := draft.BillingMonths != nil && *draft.BillingMonths >= 0 &&
			*draft.BillingMonths <= 120 && currencyCode.MatchString(draft.Currency)
		if !completeTerms && (kind == "community" || draft.Availability != "sold_out" ||
			itemProductID([]string{draft.PurchaseURL}) == "") {
			continue
		}
		if !completeTerms {
			draft.BillingMonths = nil
		}
		result := prepareOffer(merchant, kind, source, candidate, document, draft, quote, now)
		results = append(results, result)
	}
	return results
}

func containsPrice(text, price string) bool {
	value, err := strconv.ParseFloat(price, 64)
	if err != nil || value < 0 {
		return false
	}
	for _, match := range moneyPattern.FindAllString(text, -1) {
		if candidate, err := strconv.ParseFloat(strings.ReplaceAll(match, ",", ""), 64); err == nil && candidate == value {
			return true
		}
	}
	return false
}

func (p *Pipeline) identifyMerchant(source Source, author string, document model.Document, modelName string) (Merchant, string) {
	if document.Official {
		parsed, valid := publicURL(document.URL)
		if valid {
			if owner := p.merchantHost[parsed.Hostname()]; owner.ID != "" {
				return owner, "website"
			}
		}
	}
	if source.Kind == "telegram" {
		return p.merchantByID[source.Merchant], "telegram"
	}
	for _, merchant := range p.settings.Merchants {
		if author != "" && slices.ContainsFunc(merchant.ForumAccounts[source.Forum], func(account string) bool {
			return strings.EqualFold(strings.TrimSpace(account), strings.TrimSpace(author))
		}) {
			return merchant, "merchant_forum"
		}
	}
	for _, merchant := range p.settings.Merchants {
		if labelKey(merchant.Name) == labelKey(modelName) || labelKey(merchant.ID) == labelKey(modelName) ||
			slices.ContainsFunc(merchant.Aliases, func(alias string) bool { return labelKey(alias) == labelKey(modelName) }) {
			return merchant, "community"
		}
	}
	return Merchant{ID: labelKey(modelName), Name: strings.TrimSpace(modelName)}, "community"
}

func findPurchaseURL(raw string, documents []model.Document) string {
	for _, document := range documents {
		if link := observedLink(document.Links, raw); link != "" {
			if parsed, valid := publicURL(link); valid && parsed.Hostname() != "t.me" &&
				!strings.HasSuffix(parsed.Hostname(), "nodeseek.com") && parsed.Hostname() != "lowendtalk.com" {
				return link
			}
		}
		if document.Official && canonicalURL(raw) != "" && canonicalURL(raw) == canonicalURL(document.URL) {
			return document.URL
		}
	}
	return ""
}

func prepareOffer(merchant Merchant, kind string, source Source, candidate model.Candidate, document model.Document, draft extractedOffer, quote string, now time.Time) model.OfferWithEvidence {
	rank := 1
	var verifiedAt *time.Time
	if kind == "website" {
		rank = 3
		if draft.Price != "" {
			verifiedAt = &now
		}
	} else if kind != "community" {
		rank = 2
	}
	var expiresAt *time.Time
	if parsed, err := time.Parse(time.RFC3339, draft.ExpiresAt); err == nil {
		expiresAt = &parsed
	}
	product := itemProductID([]string{draft.PurchaseURL})
	if product != "" {
		product = "pid:" + labelKey(product)
	} else if draft.SKU != "" {
		product = "sku:" + labelKey(draft.SKU)
	}
	var key, planKey string
	if draft.BillingMonths != nil && currencyCode.MatchString(draft.Currency) {
		eligibility := draft.Eligibility
		if eligibility == "all" {
			eligibility = ""
		}
		conditions := []string{merchant.ID, labelKey(draft.Region), strconv.Itoa(*draft.BillingMonths),
			draft.Currency, labelKey(draft.Coupon), eligibility}
		key = hashText(append(conditions, firstText(product, labelKey(draft.Plan)))...)
		planKey = hashText(append(conditions, labelKey(draft.Plan))...)
	}
	observedAt := candidate.CollectedAt
	if document.Official && document.URL != candidate.Document.URL {
		observedAt = now
	}
	name, author := source.Name, candidate.Author
	if document.URL != candidate.Document.URL {
		name, author = merchant.Name, ""
	}
	return model.OfferWithEvidence{
		Record: model.Offer{
			Key:          key,
			PlanKey:      planKey,
			ProductID:    product,
			MerchantID:   merchant.ID,
			Merchant:     merchant.Name,
			Terms:        draft.OfferTerms,
			ExpiresAt:    expiresAt,
			VerifiedAt:   verifiedAt,
			EvidenceRank: rank,
			Availability: firstText(draft.Availability, "unknown"),
			OffersSeenAt: observedAt,
			ChangedAt:    now,
		},
		Evidence: model.SourceEvidence{
			Key:          hashText(kind, canonicalURL(document.URL)),
			Kind:         kind,
			Name:         name,
			URL:          document.URL,
			Author:       author,
			Quote:        limitText(quote, 1000),
			SeenAt:       observedAt,
			DocumentHash: hashDocument(document, ""),
		},
	}
}

func labelKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.Join(strings.Fields(name), "")
}
