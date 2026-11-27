package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultRetryBaseDelay = 200 * time.Millisecond
	maxRetryBackoff       = 5 * time.Second
	maxErrorBodyBytes     = 8192
)

type providerAttempt struct {
	provider   ProviderConfig
	isFailover bool
	retryIndex int // 0 for initial try, 1..N for retries on the same provider
}

func (p ProviderConfig) isConfigured() bool {
	return strings.TrimSpace(p.BaseURL) != "" && strings.TrimSpace(p.APIKey) != ""
}

// buildAttemptPlan constructs the stateless per-request retry and primary->fallback
// attempt sequence without maintaining any cross-request circuit breaker state.
func buildAttemptPlan(primary, fallback ProviderConfig, maxRetriesPerProvider int) []providerAttempt {
	if maxRetriesPerProvider < 0 {
		maxRetriesPerProvider = 0
	}

	var plan []providerAttempt
	if primary.isConfigured() {
		if primary.Name == "" {
			primary.Name = ProviderPrimary
		}
		for i := 0; i <= maxRetriesPerProvider; i++ {
			plan = append(plan, providerAttempt{
				provider:   primary,
				isFailover: false,
				retryIndex: i,
			})
		}
	}

	if fallback.isConfigured() {
		if fallback.Name == "" {
			fallback.Name = ProviderFallback
		}
		plan = append(plan, providerAttempt{
			provider:   fallback,
			isFailover: primary.isConfigured(),
			retryIndex: 0,
		})
	}

	return plan
}

// isRetryableErr returns true only when the caller context is still active and
// the error is a 429/5xx ProviderError or a transport/stream failure.
func isRetryableErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.IsRetryable()
	}
	return true
}

// sleepBackoff waits for baseDelay * 2^retryIndex (capped at maxRetryBackoff)
// while immediately aborting if ctx is cancelled.
func sleepBackoff(ctx context.Context, baseDelay time.Duration, retryIndex int) error {
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}
	if retryIndex < 0 {
		retryIndex = 0
	}
	delay := baseDelay << retryIndex
	if delay <= 0 || delay > maxRetryBackoff {
		delay = maxRetryBackoff
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func resolveModel(reqModel, providerModel string, isFailover bool) string {
	if isFailover && strings.TrimSpace(providerModel) != "" {
		return strings.TrimSpace(providerModel)
	}
	if strings.TrimSpace(reqModel) != "" {
		return strings.TrimSpace(reqModel)
	}
	return strings.TrimSpace(providerModel)
}

func parseProviderError(providerName string, resp *http.Response) error {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	pe := &ProviderError{
		Provider:   providerName,
		StatusCode: resp.StatusCode,
	}

	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if len(bodyBytes) > 0 && json.Unmarshal(bodyBytes, &envelope) == nil && envelope.Error.Message != "" {
		pe.Message = envelope.Error.Message
		pe.Type = envelope.Error.Type
		if envelope.Error.Code != nil {
			pe.Code = strings.TrimSpace(toString(envelope.Error.Code))
		}
		return pe
	}

	pe.Message = strings.TrimSpace(string(bodyBytes))
	return pe
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(b)
	}
}
