package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"goshop/pkg/config"
)

// OpenAIEmbeddingClient calls an OpenAI-compatible /embeddings endpoint.
type OpenAIEmbeddingClient struct {
	baseURL        string
	apiKey         string
	model          string
	requestTimeout time.Duration
	maxRetries     int
	retryBaseDelay time.Duration
	httpClient     *http.Client
}

// NewEmbeddingClient constructs an EmbeddingClient from EmbeddingConfig.
func NewEmbeddingClient(cfg EmbeddingConfig) *OpenAIEmbeddingClient {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	baseDelay := cfg.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}
	maxRetries := cfg.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		}
	}
	return &OpenAIEmbeddingClient{
		baseURL:        strings.TrimSpace(cfg.BaseURL),
		apiKey:         strings.TrimSpace(cfg.APIKey),
		model:          strings.TrimSpace(cfg.Model),
		requestTimeout: timeout,
		maxRetries:     maxRetries,
		retryBaseDelay: baseDelay,
		httpClient:     httpClient,
	}
}

// NewEmbeddingClientFromSchema constructs an OpenAIEmbeddingClient from config.Schema.
func NewEmbeddingClientFromSchema(cfg *config.Schema) *OpenAIEmbeddingClient {
	resolved := config.WithAgentDefaults(cfg)
	maxRetries := resolved.LLMMaxRetriesPerProvider
	if maxRetries < 0 {
		maxRetries = 0
	}
	return NewEmbeddingClient(EmbeddingConfig{
		BaseURL:        resolved.EmbeddingBaseURL,
		APIKey:         resolved.EmbeddingAPIKey,
		Model:          resolved.EmbeddingModel,
		RequestTimeout: time.Duration(resolved.LLMRequestTimeoutSec) * time.Second,
		MaxRetries:     maxRetries,
	})
}

// Configured reports whether EmbeddingBaseURL and EmbeddingAPIKey are both set.
func (c *OpenAIEmbeddingClient) Configured() bool {
	if c == nil {
		return false
	}
	return c.baseURL != "" && c.apiKey != ""
}

// CloseIdleConnections closes idle keep-alive connections on the client's HTTP transport.
func (c *OpenAIEmbeddingClient) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

type embeddingRequestBody struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponseBody struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// Embed fetches dense embedding vectors for the given input strings in order.
func (c *OpenAIEmbeddingClient) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if !c.Configured() {
		return nil, ErrLLMNotConfigured
	}
	if len(texts) == 0 {
		return [][]float32{}, nil
	}

	reqBody, err := json.Marshal(embeddingRequestBody{
		Model: c.model,
		Input: texts,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal embedding request: %w", err)
	}

	endpoint := embeddingsEndpoint(c.baseURL)
	var lastErr error

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		vectors, err := c.doEmbedOnce(ctx, endpoint, reqBody, len(texts))
		if err == nil {
			return vectors, nil
		}
		lastErr = err

		if attempt+1 <= c.maxRetries && isRetryableErr(ctx, err) {
			if sleepErr := sleepBackoff(ctx, c.retryBaseDelay, attempt); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}
		return nil, err
	}

	return nil, lastErr
}

func (c *OpenAIEmbeddingClient) doEmbedOnce(ctx context.Context, endpoint string, reqBody []byte, expectedCount int) ([][]float32, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, c.requestTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("build embedding request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseProviderError("embedding", resp)
	}

	var parsed embeddingResponseBody
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode embedding response: %w", err)
	}

	out := make([][]float32, expectedCount)
	seen := make([]bool, expectedCount)
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= expectedCount {
			return nil, fmt.Errorf("embedding response index %d out of range [0, %d)", item.Index, expectedCount)
		}
		if len(item.Embedding) == 0 {
			return nil, fmt.Errorf("embedding vector at index %d is empty", item.Index)
		}
		out[item.Index] = item.Embedding
		seen[item.Index] = true
	}
	for i, ok := range seen {
		if !ok {
			return nil, fmt.Errorf("embedding response missing vector at index %d", i)
		}
	}
	return out, nil
}

func embeddingsEndpoint(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(base, "/embeddings") {
		return base
	}
	return base + "/embeddings"
}
