package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"goshop/pkg/apperror"
	"goshop/pkg/config"
)

type trackingBody struct {
	io.ReadCloser
	closed atomic.Bool
	onClose func()
}

func (b *trackingBody) Close() error {
	if b.closed.CompareAndSwap(false, true) && b.onClose != nil {
		b.onClose()
	}
	return b.ReadCloser.Close()
}

type countingTransport struct {
	base       *http.Transport
	closeCount atomic.Int64
}

func (t *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &trackingBody{
		ReadCloser: resp.Body,
		onClose: func() {
			t.closeCount.Add(1)
		},
	}
	return resp, nil
}

func TestStreamChat_ConcurrentDisconnect_NoGoroutineLeak(t *testing.T) {
	const concurrency = 32

	var (
		upstreamDisconnects atomic.Int64
		serverWG            sync.WaitGroup
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverWG.Add(1)
		defer serverWG.Done()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = fmt.Fprint(w, "data: {\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}

		// Block until client disconnects so cancel() must interrupt bufio.Reader.
		<-r.Context().Done()
		upstreamDisconnects.Add(1)
	}))

	tr := http.DefaultTransport.(*http.Transport).Clone()
	ctr := &countingTransport{base: tr}
	httpClient := &http.Client{Transport: ctr}

	client := NewClient(ClientConfig{
		Primary: ProviderConfig{
			Name:    ProviderPrimary,
			BaseURL: srv.URL,
			APIKey:  "sk-test",
			Model:   "gpt-4o-mini",
		},
		RequestTimeout:        10 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        5 * time.Millisecond,
		HTTPClient:            httpClient,
	})

	var clientWG sync.WaitGroup
	startGate := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		clientWG.Add(1)
		go func() {
			defer clientWG.Done()
			<-startGate

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			ch, err := client.StreamChat(ctx, ChatRequest{
				Messages: []Message{{Role: RoleUser, Content: "hello"}},
			})
			if !assert.NoError(t, err) {
				return
			}

			ev, ok := <-ch
			assert.True(t, ok, "expected at least one delta event before cancel")
			assert.Equal(t, StreamEventDelta, ev.Type)
			assert.Equal(t, "chunk", ev.Delta)

			// Force mid-stream client disconnect while upstream is blocked.
			cancel()
			for range ch {
			}
		}()
	}

	close(startGate)
	clientWG.Wait()
	serverWG.Wait()

	srv.Close()
	tr.CloseIdleConnections()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()

	assert.Equal(t, int64(concurrency), ctr.closeCount.Load(), "every upstream resp.Body must be closed")
	assert.Equal(t, int64(concurrency), upstreamDisconnects.Load(), "every upstream handler must observe disconnect")
	goleak.VerifyNone(t)
}

func TestFailover_429And502_SwitchesToFallback(t *testing.T) {
	var primaryCalls atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := primaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited","type":"rate_limit_error"}}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"bad gateway"}}`))
	}))
	defer primarySrv.Close()

	var fallbackCalls atomic.Int32
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		assert.Equal(t, "Bearer sk-fallback", r.Header.Get("Authorization"))

		var payload map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.Equal(t, "backup-model", payload["model"])

		if stream, _ := payload["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"model\":\"backup-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"model\":\"backup-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"model":"backup-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"fallback reply"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}
		}`))
	}))
	defer fallbackSrv.Close()

	client := NewClient(ClientConfig{
		Primary: ProviderConfig{
			Name:    ProviderPrimary,
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: ProviderConfig{
			Name:    ProviderFallback,
			BaseURL: fallbackSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "backup-model",
		},
		RequestTimeout:        2 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        5 * time.Millisecond,
	})
	defer client.CloseIdleConnections()

	resp, err := client.CompleteChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "ping"}},
	})
	require.NoError(t, err)
	assert.Equal(t, int32(2), primaryCalls.Load(), "primary should be attempted 1 + 1 retry")
	assert.Equal(t, int32(1), fallbackCalls.Load(), "fallback should be called once")
	assert.Equal(t, "fallback reply", resp.Content)
	assert.Equal(t, ProviderFallback, resp.UsedProvider)
	assert.Equal(t, "backup-model", resp.ModelUsed)
	assert.True(t, resp.FailoverUsed)
	assert.GreaterOrEqual(t, resp.FailoverLatencyMS, int64(0))
	assert.Equal(t, 16, resp.Usage.TotalTokens)

	// Reset counters and verify StreamChat failover path too.
	primaryCalls.Store(0)
	fallbackCalls.Store(0)

	ch, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "ping"}},
	})
	require.NoError(t, err)

	var events []StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	require.Len(t, events, 2)
	assert.Equal(t, StreamEventDelta, events[0].Type)
	assert.Equal(t, "ok", events[0].Delta)
	assert.True(t, events[0].FailoverUsed)
	assert.Equal(t, StreamEventDone, events[1].Type)
	assert.Equal(t, ProviderFallback, events[1].UsedProvider)
	assert.Equal(t, "backup-model", events[1].ModelUsed)
	assert.True(t, events[1].FailoverUsed)
	require.NotNil(t, events[1].Usage)
	assert.Equal(t, 12, events[1].Usage.TotalTokens)
	assert.Equal(t, int32(2), primaryCalls.Load())
	assert.Equal(t, int32(1), fallbackCalls.Load())
}

func TestFailover_TransportTimeout_SwitchesToFallback(t *testing.T) {
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"backup-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}
		}`))
	}))
	defer fallbackSrv.Close()

	client := NewClient(ClientConfig{
		Primary: ProviderConfig{
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: ProviderConfig{
			BaseURL: fallbackSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "backup-model",
		},
		RequestTimeout:        50 * time.Millisecond,
		MaxRetriesPerProvider: 0,
		RetryBaseDelay:        5 * time.Millisecond,
	})
	defer client.CloseIdleConnections()

	resp, err := client.CompleteChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "hello"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "recovered", resp.Content)
	assert.True(t, resp.FailoverUsed)
	assert.Equal(t, ProviderFallback, resp.UsedProvider)
}

func TestStreamChat_DoesNotReplayAfterDeltaEmitted(t *testing.T) {
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer primarySrv.Close()

	var fallbackCalls atomic.Int32
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer fallbackSrv.Close()

	client := NewClient(ClientConfig{
		Primary: ProviderConfig{
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: ProviderConfig{
			BaseURL: fallbackSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "backup-model",
		},
		RequestTimeout:        2 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        5 * time.Millisecond,
	})
	defer client.CloseIdleConnections()

	ch, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "stream"}},
	})
	require.NoError(t, err)

	var events []StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}

	require.GreaterOrEqual(t, len(events), 2)
	assert.Equal(t, StreamEventDelta, events[0].Type)
	assert.Equal(t, "partial", events[0].Delta)
	last := events[len(events)-1]
	assert.Equal(t, StreamEventError, last.Type)
	assert.Error(t, last.Err)
	assert.Equal(t, int32(0), fallbackCalls.Load(), "must never failover/replay after emitting a delta")
}

func TestFailover_NonRetryable400_And_ContextCancelDuringBackoff(t *testing.T) {
	var fallbackCalls atomic.Int32
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer fallbackSrv.Close()

	badReqSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid schema"}}`))
	}))
	defer badReqSrv.Close()

	client400 := NewClient(ClientConfig{
		Primary:        ProviderConfig{BaseURL: badReqSrv.URL, APIKey: "sk-1", Model: "m1"},
		Fallback:       ProviderConfig{BaseURL: fallbackSrv.URL, APIKey: "sk-2", Model: "m2"},
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer client400.CloseIdleConnections()

	_, err := client400.CompleteChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "test"}},
	})
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusBadRequest, pe.StatusCode)
	assert.Equal(t, int32(0), fallbackCalls.Load())

	// Context cancellation during retry backoff must return immediately without waiting.
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv503.Close()

	clientBackoff := NewClient(ClientConfig{
		Primary:               ProviderConfig{BaseURL: srv503.URL, APIKey: "sk-1", Model: "m1"},
		Fallback:              ProviderConfig{BaseURL: fallbackSrv.URL, APIKey: "sk-2", Model: "m2"},
		MaxRetriesPerProvider: 2,
		RetryBaseDelay:        2 * time.Second,
	})
	defer clientBackoff.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = clientBackoff.CompleteChat(ctx, ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "test"}},
	})
	elapsed := time.Since(start)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, elapsed, 500*time.Millisecond)
	assert.Equal(t, int32(0), fallbackCalls.Load())
}

func TestClient_Unconfigured_ReturnsErrLLMNotConfigured(t *testing.T) {
	chatClient := NewClientFromSchema(&config.Schema{})
	assert.False(t, chatClient.Configured())

	_, err := chatClient.CompleteChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	require.ErrorIs(t, err, ErrLLMNotConfigured)

	var appErr *apperror.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)

	_, err = chatClient.StreamChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	require.ErrorIs(t, err, ErrLLMNotConfigured)

	embedClient := NewEmbeddingClientFromSchema(&config.Schema{})
	assert.False(t, embedClient.Configured())

	_, err = embedClient.Embed(context.Background(), []string{"test"})
	require.ErrorIs(t, err, ErrLLMNotConfigured)
}

func TestCompleteChat_ToolCallingAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatCompletionPayload
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Len(t, req.Tools, 1)
		assert.Equal(t, "search_catalog", req.Tools[0].Function.Name)
		require.Len(t, req.Messages, 2)
		assert.Equal(t, "call_prev", req.Messages[1].ToolCallID)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model":"gpt-4o-mini",
			"choices":[{
				"index":0,
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[{"id":"call_123","type":"function","function":{"name":"search_catalog","arguments":"{\"q\":\"headphones\"}"}}]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{"prompt_tokens":21,"completion_tokens":9,"total_tokens":30}
		}`))
	}))
	defer srv.Close()

	client := NewClientFromSchema(&config.Schema{
		LLMPrimaryBaseURL: srv.URL,
		LLMPrimaryAPIKey:  "sk-test",
	})
	defer client.CloseIdleConnections()
	assert.True(t, client.Configured())

	resp, err := client.CompleteChat(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Content: "find headphones"},
			{Role: RoleTool, ToolCallID: "call_prev", Content: "{}"},
		},
		Tools: []ToolDefinition{{
			Type: "function",
			Function: FunctionDefinition{
				Name:       "search_catalog",
				Parameters: json.RawMessage(`{"type":"object"}`),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, "tool_calls", resp.FinishReason)
	assert.Equal(t, ProviderPrimary, resp.UsedProvider)
	assert.Equal(t, "gpt-4o-mini", resp.ModelUsed)
	assert.False(t, resp.FailoverUsed)
	assert.Equal(t, 21, resp.Usage.PromptTokens)
	assert.Equal(t, 9, resp.Usage.CompletionTokens)
	assert.Equal(t, 30, resp.Usage.TotalTokens)
	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "call_123", resp.ToolCalls[0].ID)
	assert.Equal(t, "search_catalog", resp.ToolCalls[0].Function.Name)
	assert.Equal(t, `{"q":"headphones"}`, resp.ToolCalls[0].Function.Arguments)
}

func TestEmbedding_1536DimAndErrors(t *testing.T) {
	const dim = 1536

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		assert.Equal(t, "Bearer sk-embed", r.Header.Get("Authorization"))

		var body embeddingRequestBody
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "text-embedding-3-small", body.Model)

		if len(body.Input) == 1 && body.Input[0] == "trigger-400" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad input"}}`))
			return
		}
		if len(body.Input) == 1 && body.Input[0] == "trigger-missing" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}

		if n == 1 {
			// Inject transient 429 to verify retry works on embedding requests too.
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
			return
		}

		vec0 := make([]float32, dim)
		vec1 := make([]float32, dim)
		vec0[0] = 0.25
		vec1[0] = 0.75

		w.Header().Set("Content-Type", "application/json")
		// Intentionally return index 1 before index 0 to verify index-based ordering.
		resp := map[string]any{
			"data": []map[string]any{
				{"index": 1, "embedding": vec1},
				{"index": 0, "embedding": vec0},
			},
		}
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))
	defer srv.Close()

	embedClient := NewEmbeddingClient(EmbeddingConfig{
		BaseURL:        srv.URL,
		APIKey:         "sk-embed",
		Model:          "text-embedding-3-small",
		RequestTimeout: 2 * time.Second,
		MaxRetries:     1,
		RetryBaseDelay: 5 * time.Millisecond,
	})
	defer embedClient.CloseIdleConnections()
	assert.True(t, embedClient.Configured())

	vecs, err := embedClient.Embed(context.Background(), []string{"first", "second"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	assert.Len(t, vecs[0], dim)
	assert.Len(t, vecs[1], dim)
	assert.InDelta(t, 0.25, vecs[0][0], 1e-6)
	assert.InDelta(t, 0.75, vec1Value(vecs[1]), 1e-6)
	assert.Equal(t, int32(2), calls.Load())

	_, err = embedClient.Embed(context.Background(), []string{"trigger-400"})
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, http.StatusBadRequest, pe.StatusCode)

	_, err = embedClient.Embed(context.Background(), []string{"trigger-missing"})
	require.Error(t, err)

	emptyVecs, err := embedClient.Embed(context.Background(), nil)
	require.NoError(t, err)
	assert.Empty(t, emptyVecs)
}

func vec1Value(v []float32) float32 {
	if len(v) == 0 {
		return 0
	}
	return v[0]
}

func TestStreamChat_InlineSSEError_TriggersFailover(t *testing.T) {
	var primaryCalls, fallbackCalls atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"error\":{\"code\":\"TRANSPORT\",\"status\":502,\"message\":\"upstream fetch failed\"}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"model\":\"backup-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered-from-inline-502\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"model\":\"backup-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer fallbackSrv.Close()

	client := NewClient(ClientConfig{
		Primary: ProviderConfig{
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: ProviderConfig{
			BaseURL: fallbackSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "backup-model",
		},
		RequestTimeout:        2 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        5 * time.Millisecond,
	})
	defer client.CloseIdleConnections()

	ch, err := client.StreamChat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "ping"}},
	})
	require.NoError(t, err)

	var events []StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	require.Len(t, events, 2)
	assert.Equal(t, StreamEventDelta, events[0].Type)
	assert.Equal(t, "recovered-from-inline-502", events[0].Delta)
	assert.True(t, events[0].FailoverUsed)
	assert.Equal(t, StreamEventDone, events[1].Type)
	assert.Equal(t, ProviderFallback, events[1].UsedProvider)
	assert.Equal(t, int32(2), primaryCalls.Load())
	assert.Equal(t, int32(1), fallbackCalls.Load())
}
