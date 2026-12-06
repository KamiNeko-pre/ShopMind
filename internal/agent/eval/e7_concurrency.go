package eval

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"

	"goshop/internal/agent/loop"
	"goshop/internal/agent/model"
	httpServer "goshop/internal/server/http"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/jtoken"
	"goshop/pkg/llm"
	"goshop/pkg/redis"
)

// E7Report captures all three E7 verification pillars:
// 1. Concurrent SSE disconnect 0-leak verification
// 2. 30% 429/502 fault-injection failover comparison (U1% -> U2% + T_fail ms)
// 3. >=32 concurrent full-stack HTTP/JWT/Session/Tool/SSE load test (B: mock_llm_10ms, optional A: live)
type E7Report struct {
	Experiment             string                  `json:"experiment"`
	GeneratedAt            string                  `json:"generated_at"`
	Concurrency            int                     `json:"concurrency"`
	LLMMode                string                  `json:"llm_mode"`
	HonestyNotice          string                  `json:"honesty_notice"`
	SSEDisconnectCheck     SSEDisconnectReport     `json:"sse_disconnect_check"`
	FailoverFaultInjection FailoverInjectionReport `json:"failover_fault_injection"`
	FullStackLoadMock10MS  FullStackLoadReport     `json:"full_stack_load_mock_10ms"`
	FullStackLoadLive      *FullStackLoadReport    `json:"full_stack_load_live"`
}

// SSEDisconnectReport summarizes N concurrent mid-stream disconnect leak checks.
type SSEDisconnectReport struct {
	Concurrency           int   `json:"concurrency"`
	BodyCloseCount        int64 `json:"body_close_count"`
	UpstreamDisconnects   int64 `json:"upstream_disconnects"`
	GoroutinesBefore      int   `json:"goroutines_before"`
	GoroutinesAfter       int   `json:"goroutines_after"`
	GoroutineDelta        int   `json:"goroutine_delta"`
	ZeroBodyAndDisconnect bool  `json:"zero_body_leak_and_full_disconnect"`
}

// FailoverInjectionReport compares single-provider vs primary->fallback failover under 30% 429/502 fault injection.
type FailoverInjectionReport struct {
	TotalRequests           int          `json:"total_requests"`
	InjectedFaultRatePct    float64      `json:"injected_fault_rate_pct"`
	Injected429Count        int          `json:"injected_429_count"`
	Injected502Count        int          `json:"injected_502_count"`
	SingleProviderSuccess   int          `json:"single_provider_success"`
	SingleProviderAvailPct  float64      `json:"single_provider_availability_pct"`
	SingleProviderLatencyMS LatencyStats `json:"single_provider_latency_ms"`
	FailoverSuccess         int          `json:"failover_success"`
	FailoverTriggeredCount  int          `json:"failover_triggered_count"`
	FailoverAvailPct        float64      `json:"failover_availability_pct"`
	FailoverLatencyMS       LatencyStats `json:"failover_all_requests_latency_ms"`
	FailoverTailTFailMS     LatencyStats `json:"failover_trigger_t_fail_ms"`
}

// FullStackLoadReport measures N-concurrency HTTP/JWT/Session/Tool/SSE runtime behavior.
type FullStackLoadReport struct {
	Executed            bool         `json:"executed"`
	Reason              string       `json:"reason,omitempty"`
	LLMMode             string       `json:"llm_mode"`
	Concurrency         int          `json:"concurrency"`
	TotalSessions       int          `json:"total_sessions"`
	Succeeded           int          `json:"succeeded"`
	Failed              int          `json:"failed"`
	MockUpstreamDelayMS int64        `json:"mock_upstream_delay_ms,omitempty"`
	TotalSSEEvents      int64        `json:"total_sse_events"`
	ToolCallsExecuted   int64        `json:"tool_calls_executed"`
	EndToEndLatencyMS   LatencyStats `json:"end_to_end_latency_ms"`
	UpstreamLLMLatency  LatencyStats `json:"upstream_llm_latency_ms"`
	RuntimeOverheadMS   LatencyStats `json:"runtime_overhead_ms"`
	TTFTMS              LatencyStats `json:"ttft_ms"`
	WallTimeMS          int64        `json:"wall_time_ms"`
}

type evalTrackingBody struct {
	io.ReadCloser
	closed  atomic.Bool
	onClose func()
}

func (b *evalTrackingBody) Close() error {
	if b.closed.CompareAndSwap(false, true) && b.onClose != nil {
		b.onClose()
	}
	return b.ReadCloser.Close()
}

type evalCountingTransport struct {
	base       *http.Transport
	closeCount atomic.Int64
}

func (t *evalCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &evalTrackingBody{
		ReadCloser: resp.Body,
		onClose: func() {
			t.closeCount.Add(1)
		},
	}
	return resp, nil
}

// RunE7 executes all E7 concurrency, leak, failover, and runtime overhead experiments and writes e7_streaming_concurrency.json.
func RunE7(ctx context.Context, cfg Config) (*E7Report, error) {
	cfg = cfg.WithDefaults()
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = DefaultConcurrency
	}

	sseReport, err := RunE7SSEDisconnectCheck(ctx, concurrency)
	if err != nil {
		return nil, fmt.Errorf("e7 sse disconnect check: %w", err)
	}

	failoverReport, err := RunE7FailoverFaultInjection(ctx, 100, 30, 5*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("e7 failover fault injection: %w", err)
	}

	mockLoad, err := runE7FullStackLoadMock10MS(ctx, cfg, concurrency)
	if err != nil {
		return nil, fmt.Errorf("e7 fullstack mock_llm_10ms load: %w", err)
	}

	var liveLoad *FullStackLoadReport
	useLive, _, modeErr := ResolveLLMMode(cfg.Mode, cfg.Schema)
	if modeErr != nil && strings.EqualFold(cfg.Mode, ModeLive) {
		return nil, modeErr
	}
	if useLive {
		liveRes, liveErr := runE7FullStackLoadLive(ctx, cfg, concurrency)
		if liveErr != nil {
			liveLoad = &FullStackLoadReport{
				Executed:    false,
				Reason:      liveErr.Error(),
				LLMMode:     LLMModeLive,
				Concurrency: concurrency,
			}
		} else {
			liveLoad = liveRes
		}
	} else {
		liveLoad = &FullStackLoadReport{
			Executed:    false,
			Reason:      "no_live_llm_key_or_mock_mode",
			LLMMode:     LLMModeLive,
			Concurrency: concurrency,
		}
	}

	llmMode := LLMModeMock10MS
	if liveLoad != nil && liveLoad.Executed {
		llmMode = "mock_llm_10ms+live"
	}

	report := &E7Report{
		Experiment:             "E7_Streaming_Concurrency_Leak_Failover",
		GeneratedAt:            nowUTCISO(),
		Concurrency:            concurrency,
		LLMMode:                llmMode,
		HonestyNotice:          "B-mode measures full Go runtime overhead (JWT + PG16 session/trace + Tool + SSE) against a fixed 10ms mock SSE upstream (llm_mode=mock_llm_10ms). A-mode live TTFT runs only when real LLM credentials are configured.",
		SSEDisconnectCheck:     sseReport,
		FailoverFaultInjection: failoverReport,
		FullStackLoadMock10MS:  *mockLoad,
		FullStackLoadLive:      liveLoad,
	}

	if _, err := WriteJSONArtifact(cfg.OutDir, "e7_streaming_concurrency.json", report); err != nil {
		return nil, err
	}
	return report, nil
}

// RunE7SSEDisconnectCheck verifies N concurrent SSE streams close upstream bodies and disconnect handlers cleanly.
func RunE7SSEDisconnectCheck(ctx context.Context, concurrency int) (SSEDisconnectReport, error) {
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	goroutinesBefore := runtime.NumGoroutine()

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

		_, _ = fmt.Fprint(w, "data: {\"model\":\"mock-sse\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}

		<-r.Context().Done()
		upstreamDisconnects.Add(1)
	}))

	tr := http.DefaultTransport.(*http.Transport).Clone()
	ctr := &evalCountingTransport{base: tr}
	httpClient := &http.Client{Transport: ctr}

	client := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: srv.URL,
			APIKey:  "sk-e7-leak-check",
			Model:   "mock-sse",
		},
		RequestTimeout:        10 * time.Second,
		MaxRetriesPerProvider: 0,
		RetryBaseDelay:        5 * time.Millisecond,
		HTTPClient:            httpClient,
	})

	var (
		clientWG sync.WaitGroup
		firstErr atomic.Value
	)
	startGate := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		clientWG.Add(1)
		go func() {
			defer clientWG.Done()
			<-startGate

			reqCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			ch, err := client.StreamChat(reqCtx, llm.ChatRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
			})
			if err != nil {
				firstErr.CompareAndSwap(nil, err)
				return
			}
			ev, ok := <-ch
			if !ok || ev.Type != llm.StreamEventDelta {
				firstErr.CompareAndSwap(nil, errors.New("expected delta event before disconnect"))
				return
			}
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

	// Allow HTTP transport read/write loops a short settle window before sampling goroutines.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= goroutinesBefore {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	goroutinesAfter := runtime.NumGoroutine()

	if v := firstErr.Load(); v != nil {
		return SSEDisconnectReport{}, v.(error)
	}

	bodyClosed := ctr.closeCount.Load()
	upDisc := upstreamDisconnects.Load()
	return SSEDisconnectReport{
		Concurrency:           concurrency,
		BodyCloseCount:        bodyClosed,
		UpstreamDisconnects:   upDisc,
		GoroutinesBefore:      goroutinesBefore,
		GoroutinesAfter:       goroutinesAfter,
		GoroutineDelta:        goroutinesAfter - goroutinesBefore,
		ZeroBodyAndDisconnect: bodyClosed == int64(concurrency) && upDisc == int64(concurrency),
	}, nil
}

// RunE7FailoverFaultInjection injects faultRatePct 429/502 errors on primary and compares
// single-provider availability (U1%) vs primary->fallback failover availability (U2%) and T_fail ms.
func RunE7FailoverFaultInjection(ctx context.Context, totalRequests, faultRatePct int, retryBackoff time.Duration) (FailoverInjectionReport, error) {
	if totalRequests <= 0 {
		totalRequests = 100
	}
	if faultRatePct <= 0 {
		faultRatePct = 30
	}
	if retryBackoff <= 0 {
		retryBackoff = 5 * time.Millisecond
	}

	var (
		injected429 atomic.Int64
		injected502 atomic.Int64
	)

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		slot := 0
		if len(reqBody.Messages) > 0 {
			content := reqBody.Messages[0].Content
			if dash := strings.LastIndexByte(content, '-'); dash >= 0 {
				_, _ = fmt.Sscanf(content[dash+1:], "%d", &slot)
			}
		}

		// Deterministic faultRatePct% fault injection keyed by logical request slot
		// so retries on a faulty primary slot consistently trigger primary->fallback failover.
		mod := slot % 100
		if mod < faultRatePct {
			w.Header().Set("Content-Type", "application/json")
			if mod%2 == 0 {
				injected429.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"injected 429 rate limit","type":"rate_limit_error"}}`))
			} else {
				injected502.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"injected 502 bad gateway"}}`))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"primary-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok-primary"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`))
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"model":"fallback-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok-fallback"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`))
	}))
	defer fallbackSrv.Close()

	// Arm 1: single provider (no failover, no retries).
	singleClient := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		RequestTimeout:        2 * time.Second,
		MaxRetriesPerProvider: 0,
		RetryBaseDelay:        retryBackoff,
	})
	defer singleClient.CloseIdleConnections()

	// Arm 2: primary + fallback failover (1 retry on primary, then automatic fallback).
	failoverClient := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primarySrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: llm.ProviderConfig{
			Name:    llm.ProviderFallback,
			BaseURL: fallbackSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "fallback-model",
		},
		RequestTimeout:        2 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        retryBackoff,
	})
	defer failoverClient.CloseIdleConnections()

	singleLatencies := make([]float64, 0, totalRequests)
	singleSuccess := 0
	for i := 0; i < totalRequests; i++ {
		t0 := time.Now()
		_, err := singleClient.CompleteChat(ctx, llm.ChatRequest{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: fmt.Sprintf("single-%d", i)}},
		})
		singleLatencies = append(singleLatencies, float64(time.Since(t0).Microseconds())/1000.0)
		if err == nil {
			singleSuccess++
		}
	}

	injected429Arm1 := int(injected429.Load())
	injected502Arm1 := int(injected502.Load())

	failoverLatencies := make([]float64, 0, totalRequests)
	tFailLatencies := make([]float64, 0, totalRequests)
	failoverSuccess := 0
	failoverTriggered := 0

	for i := 0; i < totalRequests; i++ {
		t0 := time.Now()
		resp, err := failoverClient.CompleteChat(ctx, llm.ChatRequest{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: fmt.Sprintf("failover-%d", i)}},
		})
		elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
		failoverLatencies = append(failoverLatencies, elapsedMS)
		if err == nil {
			failoverSuccess++
			if resp != nil && resp.FailoverUsed {
				failoverTriggered++
				tFailLatencies = append(tFailLatencies, elapsedMS)
			}
		}
	}

	return FailoverInjectionReport{
		TotalRequests:           totalRequests,
		InjectedFaultRatePct:    round2(float64(injected429Arm1+injected502Arm1) * 100.0 / float64(totalRequests)),
		Injected429Count:        injected429Arm1,
		Injected502Count:        injected502Arm1,
		SingleProviderSuccess:   singleSuccess,
		SingleProviderAvailPct:  round2(float64(singleSuccess) * 100.0 / float64(totalRequests)),
		SingleProviderLatencyMS: ComputeLatencyStats(singleLatencies),
		FailoverSuccess:         failoverSuccess,
		FailoverTriggeredCount:  failoverTriggered,
		FailoverAvailPct:        round2(float64(failoverSuccess) * 100.0 / float64(totalRequests)),
		FailoverLatencyMS:       ComputeLatencyStats(failoverLatencies),
		FailoverTailTFailMS:     ComputeLatencyStats(tFailLatencies),
	}, nil
}

func runE7FullStackLoadMock10MS(ctx context.Context, cfg Config, concurrency int) (*FullStackLoadReport, error) {
	const mockDelay = 10 * time.Millisecond

	db, _, cleanup, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	mr, err := miniredis.Run()
	if err != nil {
		return nil, fmt.Errorf("start miniredis: %w", err)
	}
	defer mr.Close()
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	var (
		llmCalls   atomic.Int64
		upstreamNS atomic.Int64
	)
	// Fixed 10ms mock OpenAI SSE server exercising 1 read-only tool call + 1 final answer per session.
	mockLLMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callStart := time.Now()
		var reqBody struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)

		hasToolResp := false
		for _, m := range reqBody.Messages {
			if m.Role == llm.RoleTool {
				hasToolResp = true
				break
			}
		}

		time.Sleep(mockDelay)
		llmCalls.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		if !hasToolResp {
			chunk1 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_e7","type":"function","function":{"name":"search_catalog_and_reviews","arguments":"{\"query\":\"WH-1000XM5\",\"mode\":\"fts\",\"top_k\":3}"}}]}}]}`
			chunk2 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":40,"completion_tokens":18,"total_tokens":58}}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
		} else {
			chunk1 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"content":"WH-1000XM5 is in stock at $349.99."}}]}`
			chunk2 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":12,"total_tokens":92}}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
		}
		if flusher != nil {
			flusher.Flush()
		}
		upstreamNS.Add(time.Since(callStart).Nanoseconds())
	}))
	defer mockLLMSrv.Close()

	evalSchema := cfg.Schema
	evalSchema.LLMPrimaryBaseURL = mockLLMSrv.URL
	evalSchema.LLMPrimaryAPIKey = "sk-mock-10ms"
	evalSchema.LLMPrimaryModel = "mock-llm-10ms"
	evalSchema.LLMFallbackBaseURL = ""
	evalSchema.LLMFallbackAPIKey = ""
	evalSchema.EmbeddingBaseURL = ""
	evalSchema.EmbeddingAPIKey = ""

	llmClient := llm.NewClientFromSchema(&evalSchema)
	defer llmClient.CloseIdleConnections()

	gin.SetMode(gin.ReleaseMode)
	logger.Initialize(config.ProductionEnv)
	srv := httpServer.NewServer(validation.New(), db, rCache).WithAgentDeps(httpServer.AgentDeps{
		Config:     &evalSchema,
		ChatClient: llmClient,
	})
	if err := srv.MapRoutes(); err != nil {
		return nil, fmt.Errorf("map routes: %w", err)
	}
	httpSrv := httptest.NewServer(srv.GetEngine())
	defer httpSrv.Close()

	return executeConcurrentFullStackSessions(ctx, httpSrv.URL, db, concurrency, LLMModeMock10MS, int64(mockDelay/time.Millisecond))
}

func runE7FullStackLoadLive(ctx context.Context, cfg Config, concurrency int) (*FullStackLoadReport, error) {
	db, _, cleanup, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	mr, err := miniredis.Run()
	if err != nil {
		return nil, fmt.Errorf("start miniredis: %w", err)
	}
	defer mr.Close()
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	llmClient := llm.NewClientFromSchema(&cfg.Schema)
	defer llmClient.CloseIdleConnections()

	gin.SetMode(gin.ReleaseMode)
	logger.Initialize(config.ProductionEnv)
	srv := httpServer.NewServer(validation.New(), db, rCache).WithAgentDeps(httpServer.AgentDeps{
		Config:     &cfg.Schema,
		ChatClient: llmClient,
	})
	if err := srv.MapRoutes(); err != nil {
		return nil, fmt.Errorf("map routes: %w", err)
	}
	httpSrv := httptest.NewServer(srv.GetEngine())
	defer httpSrv.Close()

	return executeConcurrentFullStackSessions(ctx, httpSrv.URL, db, concurrency, LLMModeLive, 0)
}

func executeConcurrentFullStackSessions(
	ctx context.Context,
	baseURL string,
	db dbs.Database,
	concurrency int,
	llmMode string,
	mockDelayMS int64,
) (*FullStackLoadReport, error) {
	token := jtoken.GenerateAccessToken(map[string]any{
		"id":   "user-customer",
		"role": "customer",
	})
	if token == "" {
		return nil, errors.New("failed to mint JWT access token for e7 load test")
	}

	httpClient := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
		},
	}
	defer httpClient.CloseIdleConnections()

	type workerSample struct {
		ok            bool
		e2eMS         float64
		ttftMS        float64
		sseEvents     int64
		toolCalls     int64
		upstreamLLMMs float64
		overheadMS    float64
	}

	results := make([]workerSample, concurrency)
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	wallStart := time.Now()

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate

			reqStart := time.Now()
			sessionID, err := createAgentSessionHTTP(ctx, httpClient, baseURL, token)
			if err != nil {
				return
			}

			sseCount, toolCount, ttftMS, traceID, err := streamAgentChatHTTP(ctx, httpClient, baseURL, token, sessionID, "Recommend Sony WH-1000XM5 wireless headphones")
			if err != nil {
				return
			}
			e2eMS := float64(time.Since(reqStart).Microseconds()) / 1000.0

			llmSpanMS := measureTraceLLMMS(ctx, db, traceID)
			overheadMS := e2eMS - llmSpanMS
			if overheadMS < 0 {
				overheadMS = 0
			}

			results[idx] = workerSample{
				ok:            true,
				e2eMS:         e2eMS,
				ttftMS:        ttftMS,
				sseEvents:     sseCount,
				toolCalls:     toolCount,
				upstreamLLMMs: llmSpanMS,
				overheadMS:    overheadMS,
			}
		}(i)
	}

	close(startGate)
	wg.Wait()
	wallMS := time.Since(wallStart).Milliseconds()

	var (
		succeeded   int
		failed      int
		totalSSE    int64
		totalTools  int64
		e2eList     = make([]float64, 0, concurrency)
		ttftList    = make([]float64, 0, concurrency)
		llmList     = make([]float64, 0, concurrency)
		overheadLst = make([]float64, 0, concurrency)
	)
	for _, r := range results {
		if !r.ok {
			failed++
			continue
		}
		succeeded++
		totalSSE += r.sseEvents
		totalTools += r.toolCalls
		e2eList = append(e2eList, r.e2eMS)
		ttftList = append(ttftList, r.ttftMS)
		llmList = append(llmList, r.upstreamLLMMs)
		overheadLst = append(overheadLst, r.overheadMS)
	}

	return &FullStackLoadReport{
		Executed:            true,
		LLMMode:             llmMode,
		Concurrency:         concurrency,
		TotalSessions:       concurrency,
		Succeeded:           succeeded,
		Failed:              failed,
		MockUpstreamDelayMS: mockDelayMS,
		TotalSSEEvents:      totalSSE,
		ToolCallsExecuted:   totalTools,
		EndToEndLatencyMS:   ComputeLatencyStats(e2eList),
		UpstreamLLMLatency:  ComputeLatencyStats(llmList),
		RuntimeOverheadMS:   ComputeLatencyStats(overheadLst),
		TTFTMS:              ComputeLatencyStats(ttftList),
		WallTimeMS:          wallMS,
	}, nil
}

func createAgentSessionHTTP(ctx context.Context, client *http.Client, baseURL, token string) (string, error) {
	body := []byte(`{"scene":"pre_purchase"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/agent/sessions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("create session status %d", resp.StatusCode)
	}
	var env struct {
		Result struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return "", err
	}
	if env.Result.ID == "" {
		return "", errors.New("empty session id")
	}
	return env.Result.ID, nil
}

func streamAgentChatHTTP(
	ctx context.Context,
	client *http.Client,
	baseURL, token, sessionID, message string,
) (sseEvents int64, toolCalls int64, ttftMS float64, traceID string, err error) {
	payload, _ := json.Marshal(map[string]any{
		"session_id": sessionID,
		"message":    message,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/agent/chat/stream", bytes.NewReader(payload))
	if err != nil {
		return 0, 0, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	tStart := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, 0, 0, "", fmt.Errorf("stream status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	sawDone := false
	gotFirstToken := false

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		sseEvents++

		var ev loop.Event
		if unmarshalErr := json.Unmarshal([]byte(data), &ev); unmarshalErr != nil {
			continue
		}
		if ev.Type == loop.EventMeta && ev.Metadata != nil {
			if tid, ok := ev.Metadata["trace_id"].(string); ok {
				traceID = tid
			}
		}
		if !gotFirstToken && (ev.Type == loop.EventDelta || ev.Type == loop.EventToolCall || ev.Type == loop.EventDone) {
			ttftMS = float64(time.Since(tStart).Microseconds()) / 1000.0
			gotFirstToken = true
		}
		if ev.Type == loop.EventToolCall {
			toolCalls++
		}
		if ev.Type == loop.EventDone {
			sawDone = true
		}
		if ev.Type == loop.EventError {
			return sseEvents, toolCalls, ttftMS, traceID, fmt.Errorf("sse error event: %s", ev.Error)
		}
	}
	if err := scanner.Err(); err != nil {
		return sseEvents, toolCalls, ttftMS, traceID, err
	}
	if !sawDone {
		return sseEvents, toolCalls, ttftMS, traceID, errors.New("sse stream closed without done event")
	}
	if !gotFirstToken {
		ttftMS = float64(time.Since(tStart).Microseconds()) / 1000.0
	}
	return sseEvents, toolCalls, ttftMS, traceID, nil
}

func measureTraceLLMMS(ctx context.Context, db dbs.Database, traceID string) float64 {
	if db == nil || db.GetDB() == nil || strings.TrimSpace(traceID) == "" {
		return 0
	}
	var sumMS int64
	_ = db.GetDB().WithContext(ctx).
		Model(&model.AgentSpan{}).
		Select("COALESCE(SUM(latency_ms), 0)").
		Where("trace_id = ? AND span_type = ?", traceID, model.SpanTypeLLM).
		Scan(&sumMS).Error
	return float64(sumMS)
}
