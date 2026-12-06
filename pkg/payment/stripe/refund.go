package stripe

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"goshop/pkg/payment"
)

const refundMetadataKey = "goshop_refund_id"

type stripeRefund struct {
	payment.Refund
	Metadata map[string]string `json:"metadata"`
}

func (p *Provider) CreateRefund(ctx context.Context, refundID, intentID string, amount int64) (*payment.Refund, error) {
	form := url.Values{
		"payment_intent":                      {intentID},
		"amount":                              {strconv.FormatInt(amount, 10)},
		"metadata[" + refundMetadataKey + "]": {refundID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiBase+"/v1/refunds", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", "goshop_refund_"+refundID)
	var refund payment.Refund
	if err := p.requestJSON(req, "create refund", &refund); err != nil {
		// The provider may have accepted the request before its response was lost.
		existing, lookupErr := p.findRefund(ctx, intentID, refundID)
		if existing != nil {
			return existing, nil
		}
		return nil, errors.Join(err, lookupErr)
	}
	return &refund, nil
}

func (p *Provider) GetRefund(ctx context.Context, providerRefundID string) (*payment.Refund, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBase+"/v1/refunds/"+url.PathEscape(providerRefundID), nil)
	if err != nil {
		return nil, err
	}
	var refund payment.Refund
	if err := p.requestJSON(req, "get refund", &refund); err != nil {
		return nil, err
	}
	return &refund, nil
}

func (p *Provider) findRefund(ctx context.Context, intentID, refundID string) (*payment.Refund, error) {
	query := url.Values{"payment_intent": {intentID}, "limit": {"100"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBase+"/v1/refunds?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Data []stripeRefund `json:"data"`
	}
	if err := p.requestJSON(req, "list refunds", &list); err != nil {
		return nil, err
	}
	for _, candidate := range list.Data {
		if candidate.Metadata[refundMetadataKey] == refundID {
			return &candidate.Refund, nil
		}
	}
	return nil, nil
}
