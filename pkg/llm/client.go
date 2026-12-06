package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"goshop/pkg/config"
)

const defaultRequestTimeout = 45 * time.Second

// Client is a stateless, OpenAI-compatible chat client with per-request
// retry and primary->fallback failover.
type Client struct {
	primary        ProviderConfig
	fallback       ProviderConfig
	requestTimeout time.Duration
	maxRetries     int
	retryBaseDelay time.Duration
	httpClient     *http.Client
	ownsTransport  bool
}

// NewClient constructs a ChatClient from explicit ClientConfig.
func NewClient(cfg ClientConfig) *Client {
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	baseDelay := cfg.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}
	maxRetries := cfg.MaxRetriesPerProvider
	if maxRetries < 0 {
		maxRetries = 0
	}

	httpClient := cfg.HTTPClient
	ownsTransport := false
	if httpClient == nil {
		// Do not set http.Client.Timeout so long-lived SSE streams are bounded by
		// per-attempt context timeouts rather than cutting off mid-stream body reads.
		httpClient = &http.Client{
			Transport: http.DefaultTransport.(*http.Transport).Clone(),
		}
		ownsTransport = true
	}

	if cfg.Primary.Name == "" {
		cfg.Primary.Name = ProviderPrimary
	}
	if cfg.Fallback.Name == "" {
		cfg.Fallback.Name = ProviderFallback
	}

	return &Client{
		primary:        cfg.Primary,
		fallback:       cfg.Fallback,
		requestTimeout: timeout,
		maxRetries:     maxRetries,
		retryBaseDelay: baseDelay,
		httpClient:     httpClient,
		ownsTransport:  ownsTransport,
	}
}

// NewClientFromSchema constructs a ChatClient from config.Schema using WithAgentDefaults.
func NewClientFromSchema(cfg *config.Schema) *Client {
	resolved := config.WithAgentDefaults(cfg)
	maxRetries := resolved.LLMMaxRetriesPerProvider
	if maxRetries < 0 {
		maxRetries = 0
	}
	return NewClient(ClientConfig{
		Primary: ProviderConfig{
			Name:    ProviderPrimary,
			BaseURL: resolved.LLMPrimaryBaseURL,
			APIKey:  resolved.LLMPrimaryAPIKey,
			Model:   resolved.LLMPrimaryModel,
		},
		Fallback: ProviderConfig{
			Name:    ProviderFallback,
			BaseURL: resolved.LLMFallbackBaseURL,
			APIKey:  resolved.LLMFallbackAPIKey,
			Model:   resolved.LLMFallbackModel,
		},
		RequestTimeout:        time.Duration(resolved.LLMRequestTimeoutSec) * time.Second,
		MaxRetriesPerProvider: maxRetries,
	})
}

// Configured reports whether at least one provider endpoint and API key are set.
func (c *Client) Configured() bool {
	if c == nil {
		return false
	}
	return c.primary.isConfigured() || c.fallback.isConfigured()
}

// CloseIdleConnections closes any idle keep-alive connections held by the underlying HTTP client.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}

type chatCompletionPayload struct {
	Model       string           `json:"model"`
	Messages    []Message        `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	ToolChoice  any              `json:"tool_choice,omitempty"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
	Stream      bool             `json:"stream"`
}

type chatCompletionResponseBody struct {
	Model   string `json:"model"`
	Choices []struct {
		Index        int     `json:"index"`
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
}

type streamInlineError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Status  int    `json:"status"`
}

type chatStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      string     `json:"role"`
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage             `json:"usage"`
	Error *streamInlineError `json:"error,omitempty"`
}

// CompleteChat executes a non-streaming chat completion with stateless primary->fallback failover.
func (c *Client) CompleteChat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	if !c.Configured() {
		return nil, ErrLLMNotConfigured
	}

	plan := buildAttemptPlan(c.primary, c.fallback, c.maxRetries)
	callStart := time.Now()
	var lastErr error

	for i, attempt := range plan {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		modelUsed := resolveModel(req.Model, attempt.provider.Model, attempt.isFailover)
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, c.requestTimeout)
		resp, err := c.doChatHTTP(attemptCtx, attempt.provider, modelUsed, req, false)
		if err != nil {
			cancelAttempt()
			lastErr = err
			if i+1 < len(plan) && isRetryableErr(ctx, err) {
				if sleepErr := sleepBackoff(ctx, c.retryBaseDelay, attempt.retryIndex); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, err
		}

		parsed, parseErr := decodeChatCompletionResponse(resp.Body)
		_ = resp.Body.Close()
		cancelAttempt()
		if parseErr != nil {
			lastErr = parseErr
			if i+1 < len(plan) && isRetryableErr(ctx, parseErr) {
				if sleepErr := sleepBackoff(ctx, c.retryBaseDelay, attempt.retryIndex); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, parseErr
		}

		if parsed.Model != "" {
			modelUsed = parsed.Model
		}
		var failoverLatency int64
		if attempt.isFailover {
			failoverLatency = time.Since(callStart).Milliseconds()
		}
		var usage Usage
		if parsed.Usage != nil {
			usage = *parsed.Usage
		}
		choice := parsed.Choices[0]
		return &ChatResponse{
			Content:           choice.Message.Content,
			ToolCalls:         choice.Message.ToolCalls,
			FinishReason:      choice.FinishReason,
			Usage:             usage,
			UsedProvider:      attempt.provider.Name,
			ModelUsed:         modelUsed,
			FailoverUsed:      attempt.isFailover,
			FailoverLatencyMS: failoverLatency,
		}, nil
	}

	return nil, lastErr
}

// StreamChat opens an SSE chat completion stream and emits StreamEvents until completion
// or ctx cancellation. Pre-delta 429/5xx/transport failures transparently retry and failover
// without replaying already-emitted deltas.
func (c *Client) StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error) {
	if !c.Configured() {
		return nil, ErrLLMNotConfigured
	}

	plan := buildAttemptPlan(c.primary, c.fallback, c.maxRetries)
	callStart := time.Now()

	var (
		firstResp       *http.Response
		firstAttemptCtx context.Context
		firstCancel     context.CancelFunc
		firstModel      string
		startIdx        int
		lastErr         error
	)

	for i, attempt := range plan {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		modelUsed := resolveModel(req.Model, attempt.provider.Model, attempt.isFailover)
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, c.requestTimeout)
		resp, err := c.doChatHTTP(attemptCtx, attempt.provider, modelUsed, req, true)
		if err != nil {
			cancelAttempt()
			lastErr = err
			if i+1 < len(plan) && isRetryableErr(ctx, err) {
				if sleepErr := sleepBackoff(ctx, c.retryBaseDelay, attempt.retryIndex); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, err
		}

		firstResp = resp
		firstAttemptCtx = attemptCtx
		firstCancel = cancelAttempt
		firstModel = modelUsed
		startIdx = i
		break
	}

	if firstResp == nil {
		return nil, lastErr
	}

	ch := make(chan StreamEvent, 16)
	go c.runStreamLoop(ctx, req, plan, startIdx, firstResp, firstAttemptCtx, firstCancel, firstModel, callStart, ch)
	return ch, nil
}

func (c *Client) runStreamLoop(
	ctx context.Context,
	req ChatRequest,
	plan []providerAttempt,
	startIdx int,
	firstResp *http.Response,
	firstAttemptCtx context.Context,
	firstCancel context.CancelFunc,
	firstModel string,
	callStart time.Time,
	ch chan<- StreamEvent,
) {
	defer close(ch)

	emitted := false
	completed, err := c.streamSingleAttempt(
		ctx,
		firstAttemptCtx,
		firstCancel,
		firstResp,
		plan[startIdx],
		firstModel,
		callStart,
		ch,
		&emitted,
	)
	if completed {
		return
	}

	lastErr := err
	for j := startIdx + 1; j < len(plan) && !emitted && isRetryableErr(ctx, lastErr); j++ {
		if sleepErr := sleepBackoff(ctx, c.retryBaseDelay, plan[j-1].retryIndex); sleepErr != nil {
			lastErr = sleepErr
			break
		}

		attempt := plan[j]
		modelUsed := resolveModel(req.Model, attempt.provider.Model, attempt.isFailover)
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, c.requestTimeout)
		resp, reqErr := c.doChatHTTP(attemptCtx, attempt.provider, modelUsed, req, true)
		if reqErr != nil {
			cancelAttempt()
			lastErr = reqErr
			continue
		}

		completed, streamErr := c.streamSingleAttempt(
			ctx,
			attemptCtx,
			cancelAttempt,
			resp,
			attempt,
			modelUsed,
			callStart,
			ch,
			&emitted,
		)
		if completed {
			return
		}
		lastErr = streamErr
	}

	if ctx.Err() != nil {
		return
	}
	if lastErr != nil {
		emitStreamEvent(ctx, ch, StreamEvent{
			Type: StreamEventError,
			Err:  lastErr,
		})
	}
}

func (c *Client) streamSingleAttempt(
	parentCtx context.Context,
	attemptCtx context.Context,
	cancelAttempt context.CancelFunc,
	resp *http.Response,
	attempt providerAttempt,
	modelUsed string,
	callStart time.Time,
	ch chan<- StreamEvent,
	emitted *bool,
) (bool, error) {
	defer cancelAttempt()

	var closeOnce sync.Once
	closeBody := func() {
		closeOnce.Do(func() {
			_ = resp.Body.Close()
		})
	}
	defer closeBody()

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-attemptCtx.Done():
			closeBody()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-watcherDone
	}()

	var failoverLatency int64
	if attempt.isFailover {
		failoverLatency = time.Since(callStart).Milliseconds()
	}

	reader := bufio.NewReader(resp.Body)
	var (
		lastFinishReason string
		lastUsage        *Usage
		streamModel      = modelUsed
	)

	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					return emitStreamEvent(parentCtx, ch, StreamEvent{
						Type:              StreamEventDone,
						FinishReason:      lastFinishReason,
						Usage:             lastUsage,
						UsedProvider:      attempt.provider.Name,
						ModelUsed:         streamModel,
						FailoverUsed:      attempt.isFailover,
						FailoverLatencyMS: failoverLatency,
					}), nil
				}

				if data != "" {
					var chunk chatStreamChunk
					if err := json.Unmarshal([]byte(data), &chunk); err != nil {
						return false, fmt.Errorf("decode sse chunk: %w", err)
					}
					if chunk.Error != nil {
						statusCode := chunk.Error.Status
						if statusCode < 400 {
							statusCode = http.StatusBadGateway
						}
						codeStr := ""
						if chunk.Error.Code != nil {
							codeStr = fmt.Sprint(chunk.Error.Code)
						}
						return false, &ProviderError{
							Provider:   attempt.provider.Name,
							StatusCode: statusCode,
							Type:       chunk.Error.Type,
							Code:       codeStr,
							Message:    chunk.Error.Message,
						}
					}
					if chunk.Model != "" {
						streamModel = chunk.Model
					}
					if chunk.Usage != nil {
						u := *chunk.Usage
						lastUsage = &u
					}
					for _, choice := range chunk.Choices {
						if choice.FinishReason != "" {
							lastFinishReason = choice.FinishReason
						}
						if choice.Delta.Content != "" {
							*emitted = true
							if !emitStreamEvent(parentCtx, ch, StreamEvent{
								Type:              StreamEventDelta,
								Delta:             choice.Delta.Content,
								UsedProvider:      attempt.provider.Name,
								ModelUsed:         streamModel,
								FailoverUsed:      attempt.isFailover,
								FailoverLatencyMS: failoverLatency,
							}) {
								return false, parentCtx.Err()
							}
						}
						if len(choice.Delta.ToolCalls) > 0 {
							*emitted = true
							if !emitStreamEvent(parentCtx, ch, StreamEvent{
								Type:              StreamEventToolCall,
								ToolCalls:         choice.Delta.ToolCalls,
								UsedProvider:      attempt.provider.Name,
								ModelUsed:         streamModel,
								FailoverUsed:      attempt.isFailover,
								FailoverLatencyMS: failoverLatency,
							}) {
								return false, parentCtx.Err()
							}
						}
					}
				}
			}
		}

		if readErr != nil {
			if attemptCtx.Err() != nil {
				return false, attemptCtx.Err()
			}
			if errors.Is(readErr, io.EOF) {
				if *emitted && lastFinishReason != "" {
					return emitStreamEvent(parentCtx, ch, StreamEvent{
						Type:              StreamEventDone,
						FinishReason:      lastFinishReason,
						Usage:             lastUsage,
						UsedProvider:      attempt.provider.Name,
						ModelUsed:         streamModel,
						FailoverUsed:      attempt.isFailover,
						FailoverLatencyMS: failoverLatency,
					}), nil
				}
				return false, io.ErrUnexpectedEOF
			}
			return false, readErr
		}
	}
}

func emitStreamEvent(ctx context.Context, ch chan<- StreamEvent, ev StreamEvent) bool {
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *Client) doChatHTTP(
	ctx context.Context,
	provider ProviderConfig,
	model string,
	req ChatRequest,
	stream bool,
) (*http.Response, error) {
	payload := chatCompletionPayload{
		Model:       model,
		Messages:    req.Messages,
		Tools:       req.Tools,
		ToolChoice:  req.ToolChoice,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      stream,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatEndpoint(provider.BaseURL), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+provider.APIKey)
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		pe := parseProviderError(provider.Name, resp)
		_ = resp.Body.Close()
		return nil, pe
	}

	return resp, nil
}

func decodeChatCompletionResponse(r io.Reader) (*chatCompletionResponseBody, error) {
	var parsed chatCompletionResponseBody
	if err := json.NewDecoder(r).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode chat completion response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("chat completion response contained no choices")
	}
	return &parsed, nil
}

func chatEndpoint(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}
