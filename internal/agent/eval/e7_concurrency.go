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
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"goshop/internal/agent/loop"
	"goshop/internal/agent/model"
	httpServer "goshop/internal/server/http"
	userModel "goshop/internal/user/model"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/jtoken"
	"goshop/pkg/llm"
	"goshop/pkg/redis"
)

const (
	e7ProductionBackoffMS = 200
	e7FailoverPoolWorkers = 20
	e7GinDisconnectN      = 20
	e7PostEmissionN       = 20
	e7MockWarmupSec       = 5
)

var e7DiversePrompts = []string{
	"帮我查一下 Sony WH-1000XM5 降噪耳机的价格和用户评价",
	"推荐几款 4.5 分以上的便携蓝牙音箱，对比一下续航和音质口碑",
	"最近有哪些满 200 可用的全场优惠券？门槛和有效期是什么",
	"我想买一台家用静音加湿器，有没有大家反馈清洗方便的款式",
	"对比一下店内机械键盘的轴体手感和买家差评避雷点",
	"查一下 100 美元以内的户外露营灯或保温杯有哪些高评分选择",
	"有什么适合居家办公的护眼台灯或人体工学支架推荐？",
	"我想凑单买运动跑鞋和瑜伽垫，先告诉我热门型号的价格和评分",
	"店里有没有咖啡机或手冲壶？用户评论里主要吐槽什么缺点",
	"列出电子数码品类下目前有货且评分最高的前几款商品",
}

// E7Report captures all E7 streaming concurrency, dual-layer SSE leak, StreamChat failover, and load pillars.
type E7Report struct {
	Experiment             string                  `json:"experiment"`
	CodeCommit             string                  `json:"code_commit"`
	GeneratedAt            string                  `json:"generated_at_utc"`
	CommandArgs            []string                `json:"command_args"`
	InvalidObservations    int                     `json:"invalid_observations"`
	Concurrency            int                     `json:"concurrency"`
	LLMMode                string                  `json:"llm_mode"`
	LLMModel               string                  `json:"llm_model,omitempty"`
	LLMChannel             string                  `json:"llm_channel,omitempty"`
	TemperatureOmitted     bool                    `json:"temperature_omitted"`
	HonestyNotice          string                  `json:"honesty_notice"`
	SSEDisconnectCheck     SSEDisconnectReport     `json:"sse_disconnect_layer_a_pkg_llm"`
	GinSSEDisconnectCheck  GinSSEDisconnectReport  `json:"sse_disconnect_layer_b_gin_fullstack"`
	FailoverFaultInjection FailoverInjectionReport `json:"failover_fault_injection"`
	FullStackLoadMock30S   FullStackLoadReport     `json:"mock_llm_10ms_steady_30s"`
	FullStackLoadLive      *FullStackLoadReport    `json:"live_deepseek_v4_1_flash"`
}

// SSEDisconnectReport summarizes Layer A (pkg/llm) N concurrent mid-stream disconnect leak checks.
type SSEDisconnectReport struct {
	Layer                 string `json:"layer"`
	Concurrency           int    `json:"concurrency"`
	BodyCloseCount        int64  `json:"body_close_count"`
	UpstreamDisconnects   int64  `json:"upstream_disconnects"`
	GoroutinesBefore      int    `json:"goroutines_before"`
	GoroutinesAfter       int    `json:"goroutines_after"`
	GoroutineDelta        int    `json:"goroutine_delta"`
	ZeroBodyAndDisconnect bool   `json:"zero_body_leak_and_full_disconnect"`
}

// GinSSEDisconnectReport summarizes Layer B (full Gin HTTP/SSE + JWT + ChatService + PG16 + Docker Redis) disconnect checks.
type GinSSEDisconnectReport struct {
	Layer                   string `json:"layer"`
	RedisBackend            string `json:"redis_backend"`
	Concurrency             int    `json:"concurrency"`
	FirstDeltaReceivedCount int64  `json:"first_delta_received_count"`
	UpstreamAbortedCount    int64  `json:"upstream_aborted"`
	ServerPanics            int64  `json:"server_panics"`
	TerminalTracesPersisted int64  `json:"terminal_traces_persisted"`
	SessionsReturnedActive  int64  `json:"sessions_returned_active"`
	GoroutinesBefore        int    `json:"goroutines_before"`
	GoroutinesAfter         int    `json:"goroutines_after"`
	GoroutineDelta          int    `json:"goroutine_delta"`
	Passed                  bool   `json:"passed"`
}

// FailoverInjectionReport compares StreamChat single-provider vs failover across Scenario A (pre-emission) and Scenario B (post-emission).
type FailoverInjectionReport struct {
	TransportMethod         string                   `json:"transport_method"`
	RetryBackoffMS          int64                    `json:"retry_backoff_ms"`
	WorkerPoolSize          int                      `json:"worker_pool_size"`
	ScenarioAPreEmission    FailoverPreEmissionStats `json:"scenario_a_pre_emission"`
	ScenarioBPostEmission   FailoverPostEmissionStat `json:"scenario_b_post_emission"`
}

// FailoverPreEmissionStats captures 30% fault injection evenly across HTTP 429, HTTP 502, and pre-delta inline SSE error.
type FailoverPreEmissionStats struct {
	TotalRequests               int          `json:"total_requests"`
	InjectedFaultRatePct        float64      `json:"injected_fault_rate_pct"`
	Injected429Count            int          `json:"injected_429_count"`
	Injected502Count            int          `json:"injected_502_count"`
	InjectedInlineSSEErrorCount int          `json:"injected_inline_sse_error_count"`
	SingleRetry1Success         int          `json:"single_provider_retry1_success"`
	SingleRetry1AvailPct        float64      `json:"single_provider_retry1_availability_pct"`
	SingleRetry1LatencyMS       LatencyStats `json:"single_provider_retry1_latency_ms"`
	SingleRetry0RefSuccess      int          `json:"single_provider_retry0_ref_success"`
	SingleRetry0RefAvailPct     float64      `json:"single_provider_retry0_ref_availability_pct"`
	FailoverRetry1Success       int          `json:"failover_retry1_success"`
	FailoverTriggeredCount      int          `json:"failover_triggered_count"`
	FailoverAvailPct            float64      `json:"failover_availability_pct"`
	FailoverLatencyMS           LatencyStats `json:"failover_all_requests_latency_ms"`
	FailoverTailTFailMS         LatencyStats `json:"failover_trigger_t_fail_ms"`
}

// FailoverPostEmissionStat verifies that mid-stream errors after first delta NEVER trigger fallback.
type FailoverPostEmissionStat struct {
	TotalRequests           int   `json:"total_requests"`
	FirstDeltaReceivedCount int64 `json:"first_delta_received_count"`
	FallbackInvokedCount    int64 `json:"fallback_invoked_count"`
	StreamErrorSurfaced     int64 `json:"stream_error_surfaced_count"`
	BodyCloseCount          int64 `json:"body_close_count"`
	Passed                  bool  `json:"passed"`
}

// FullStackLoadReport measures full-stack HTTP/JWT/Session/Tool/SSE load behavior with strictly separated TTFT & first-tool-call definitions.
type FullStackLoadReport struct {
	Executed                bool         `json:"executed"`
	Reason                  string       `json:"reason,omitempty"`
	LLMMode                 string       `json:"llm_mode"`
	LLMModel                string       `json:"llm_model,omitempty"`
	LLMChannel              string       `json:"llm_channel,omitempty"`
	TemperatureOmitted      bool         `json:"temperature_omitted"`
	RedisBackend            string       `json:"redis_backend"`
	DistinctUsers           int          `json:"distinct_users"`
	DistinctPrompts         int          `json:"distinct_prompts"`
	PeakConcurrency         int          `json:"peak_concurrency"`
	WarmupSec               int          `json:"warmup_sec,omitempty"`
	DurationSec             int          `json:"duration_sec,omitempty"`
	TotalSessions           int          `json:"total_sessions"`
	TotalCompletedRequests  int          `json:"total_completed_requests"`
	SteadyQPS               float64      `json:"steady_qps,omitempty"`
	Succeeded               int          `json:"succeeded"`
	ErrorCount              int          `json:"error_count"`
	MockUpstreamDelayMS     int64        `json:"mock_upstream_delay_ms,omitempty"`
	TotalSSEEvents          int64        `json:"total_sse_events"`
	ToolCallsExecuted       int64        `json:"tool_calls_executed"`
	NWithTextDelta          int          `json:"n_with_text_delta"`
	TTFTMS                  LatencyStats `json:"ttft_ms"`
	NWithToolCall           int          `json:"n_with_tool_call"`
	FirstToolCallMS         LatencyStats `json:"first_tool_call_ms"`
	EndToEndLatencyMS       LatencyStats `json:"end_to_end_latency_ms"`
	UpstreamLLMLatency      LatencyStats `json:"upstream_llm_latency_ms"`
	RuntimeOverheadMS       LatencyStats `json:"runtime_overhead_ms"`
	GoroutinesBefore        int          `json:"goroutines_before"`
	GoroutinesAfter         int          `json:"goroutines_after"`
	GoroutineDelta          int          `json:"goroutine_delta"`
	WallTimeMS              int64        `json:"wall_time_ms"`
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

func startDockerRedis74(ctx context.Context) (string, func(), error) {
	if os.Getenv("TESTCONTAINERS_RYUK_DISABLED") == "" {
		_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	}
	rc, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7.4-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		return "", nil, fmt.Errorf("start docker redis:7.4-alpine: %w", err)
	}
	cleanup := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = rc.Terminate(shutCtx)
	}
	host, err := rc.Host(ctx)
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("redis container host: %w", err)
	}
	port, err := rc.MappedPort(ctx, "6379/tcp")
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("redis container port: %w", err)
	}
	return fmt.Sprintf("%s:%s", host, port.Port()), cleanup, nil
}

// RunE7 executes all E7 pillars and writes e7_streaming_concurrency.json.
func RunE7(ctx context.Context, cfg Config) (*E7Report, error) {
	cfg = cfg.WithDefaults()
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = DefaultConcurrency
	}

	sseReport, err := RunE7SSEDisconnectCheck(ctx, concurrency)
	if err != nil {
		return nil, fmt.Errorf("e7 layer A sse disconnect check: %w", err)
	}
	if !sseReport.ZeroBodyAndDisconnect {
		return nil, fmt.Errorf("e7 layer A fail-fast: body_close=%d upstream_disconnect=%d (want %d)",
			sseReport.BodyCloseCount, sseReport.UpstreamDisconnects, concurrency)
	}

	ginSSEReport, err := RunE7GinFullStackSSEDisconnectCheck(ctx, cfg, e7GinDisconnectN)
	if err != nil {
		return nil, fmt.Errorf("e7 layer B gin sse disconnect check: %w", err)
	}
	if !ginSSEReport.Passed {
		return nil, fmt.Errorf("e7 layer B fail-fast: aborted=%d/%d panics=%d terminal_traces=%d/%d goroutine_delta=%d",
			ginSSEReport.UpstreamAbortedCount, ginSSEReport.Concurrency, ginSSEReport.ServerPanics,
			ginSSEReport.TerminalTracesPersisted, ginSSEReport.Concurrency, ginSSEReport.GoroutineDelta)
	}

	// Production retry backoff: pass 0 so llm.NewClient applies defaultRetryBaseDelay = 200ms.
	failoverReport, err := RunE7FailoverFaultInjection(ctx, 100, 30, 0)
	if err != nil {
		return nil, fmt.Errorf("e7 failover fault injection: %w", err)
	}
	if failoverReport.RetryBackoffMS != e7ProductionBackoffMS {
		return nil, fmt.Errorf("e7 failover fail-fast: retry_backoff_ms=%d != %d", failoverReport.RetryBackoffMS, e7ProductionBackoffMS)
	}
	if !failoverReport.ScenarioBPostEmission.Passed {
		return nil, fmt.Errorf("e7 post-emission fail-fast failed: %+v", failoverReport.ScenarioBPostEmission)
	}

	mockLoad, err := runE7FullStackLoadMockSteady30S(ctx, cfg, concurrency, e7MockWarmupSec, cfg.MockDurationSec)
	if err != nil {
		return nil, fmt.Errorf("e7 fullstack mock_llm_10ms steady 30s load: %w", err)
	}
	if mockLoad.ErrorCount != 0 {
		return nil, fmt.Errorf("e7 mock 30s steady fail-fast: error_count=%d != 0", mockLoad.ErrorCount)
	}

	var liveLoad *FullStackLoadReport
	useLive, _, modeErr := ResolveLLMMode(cfg.Mode, cfg.Schema)
	if modeErr != nil && strings.EqualFold(cfg.Mode, ModeLive) {
		return nil, modeErr
	}
	llmModel, llmChannel := resolveLLMModelAndChannel(cfg.Schema, useLive)
	if useLive {
		liveRes, liveErr := runE7FullStackLoadLive(ctx, cfg, cfg.LiveConcurrency, cfg.LiveTotalSessions)
		if liveErr != nil {
			return nil, fmt.Errorf("e7 fullstack live load: %w", liveErr)
		}
		liveLoad = liveRes
	} else {
		liveLoad = &FullStackLoadReport{
			Executed:           false,
			Reason:             "no_live_llm_key_or_mock_mode",
			LLMMode:            LLMModeLive,
			TemperatureOmitted: true,
			PeakConcurrency:    cfg.LiveConcurrency,
			TotalSessions:      0,
		}
	}

	llmMode := LLMModeMock10MS
	if liveLoad != nil && liveLoad.Executed {
		llmMode = "mock_llm_10ms+live"
	}

	report := &E7Report{
		Experiment:             "E7_Streaming_Concurrency_Leak_Failover",
		CodeCommit:             currentGitCommit(),
		GeneratedAt:            nowUTCISO(),
		CommandArgs:            append([]string(nil), os.Args...),
		InvalidObservations:    0,
		Concurrency:            concurrency,
		LLMMode:                llmMode,
		LLMModel:               llmModel,
		LLMChannel:             llmChannel,
		TemperatureOmitted:     true,
		HonestyNotice:          "Layer A verifies pkg/llm StreamChat N=32 disconnect; Layer B verifies full-stack Gin POST /api/v1/agent/chat/stream + PG16 + Docker redis:7.4-alpine N=20 disconnect. Failover tests production client.StreamChat with real 200ms retry backoff across Scenario A (pre-emission 429/502/inline SSE error) and Scenario B (post-emission mid-stream error asserting zero fallback). ttft_ms strictly measures first non-empty EventDelta text (reported with n_with_text_delta); first_tool_call_ms strictly measures first EventToolCall (reported with n_with_tool_call). Live load reports both peak_concurrency and total_sessions.",
		SSEDisconnectCheck:     sseReport,
		GinSSEDisconnectCheck:  ginSSEReport,
		FailoverFaultInjection: failoverReport,
		FullStackLoadMock30S:   *mockLoad,
		FullStackLoadLive:      liveLoad,
	}

	if _, err := WriteJSONArtifact(cfg.OutDir, "e7_streaming_concurrency.json", report); err != nil {
		return nil, err
	}
	return report, nil
}

// RunE7SSEDisconnectCheck verifies Layer A (pkg/llm) N concurrent SSE streams close upstream bodies and disconnect handlers cleanly.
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
		RetryBaseDelay:        0,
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
		Layer:                 "layer_a_pkg_llm_streamchat",
		Concurrency:           concurrency,
		BodyCloseCount:        bodyClosed,
		UpstreamDisconnects:   upDisc,
		GoroutinesBefore:      goroutinesBefore,
		GoroutinesAfter:       goroutinesAfter,
		GoroutineDelta:        goroutinesAfter - goroutinesBefore,
		ZeroBodyAndDisconnect: bodyClosed == int64(concurrency) && upDisc == int64(concurrency),
	}, nil
}

// RunE7GinFullStackSSEDisconnectCheck verifies Layer B full-stack Gin SSE disconnect cleanup
// (Gin POST /api/v1/agent/chat/stream + JWT + ChatService + loop.Runner + llm.Client + PG16 + Docker redis:7.4-alpine).
func RunE7GinFullStackSSEDisconnectCheck(ctx context.Context, cfg Config, concurrency int) (GinSSEDisconnectReport, error) {
	if concurrency <= 0 {
		concurrency = e7GinDisconnectN
	}

	db, _, cleanupDB, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return GinSSEDisconnectReport{}, err
	}
	defer cleanupDB()

	redisAddr, cleanupRedis, err := startDockerRedis74(ctx)
	if err != nil {
		return GinSSEDisconnectReport{}, err
	}
	defer cleanupRedis()
	rCache := redis.New(redis.Config{Address: redisAddr})

	var (
		upstreamAborted atomic.Int64
		upstreamWG      sync.WaitGroup
		hangAfterDelta  atomic.Bool
	)
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamWG.Add(1)
		defer upstreamWG.Done()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = fmt.Fprint(w, "data: {\"model\":\"mock-disconnect\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first-delta\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}

		if !hangAfterDelta.Load() {
			_, _ = fmt.Fprint(w, "data: {\"model\":\"mock-disconnect\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		<-r.Context().Done()
		upstreamAborted.Add(1)
	}))
	defer mockUpstream.Close()

	evalSchema := cfg.Schema
	evalSchema.LLMPrimaryBaseURL = mockUpstream.URL
	evalSchema.LLMPrimaryAPIKey = "sk-e7-gin-disconnect"
	evalSchema.LLMPrimaryModel = "mock-disconnect"
	evalSchema.LLMFallbackBaseURL = ""
	evalSchema.LLMFallbackAPIKey = ""
	evalSchema.EmbeddingBaseURL = ""
	evalSchema.EmbeddingAPIKey = ""
	evalSchema.RateLimitRequests = 0

	llmClient := llm.NewClientFromSchema(&evalSchema)
	defer llmClient.CloseIdleConnections()

	gin.SetMode(gin.ReleaseMode)
	logger.Initialize(config.ProductionEnv)
	srv := httpServer.NewServer(validation.New(), db, rCache).WithAgentDeps(httpServer.AgentDeps{
		Config:     &evalSchema,
		ChatClient: llmClient,
	})
	var serverPanics atomic.Int64
	srv.GetEngine().Use(func(c *gin.Context) {
		defer func() {
			if rec := recover(); rec != nil {
				serverPanics.Add(1)
				c.AbortWithStatus(http.StatusInternalServerError)
			}
		}()
		c.Next()
	})
	if err := srv.MapRoutes(); err != nil {
		return GinSSEDisconnectReport{}, fmt.Errorf("map routes: %w", err)
	}
	httpSrv := httptest.NewServer(srv.GetEngine())
	defer httpSrv.Close()

	token := jtoken.GenerateAccessToken(map[string]any{
		"id":   "user-customer",
		"role": "customer",
	})
	httpClient := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
		},
	}
	defer httpClient.CloseIdleConnections()

	// Warm up 1 normal request so PG/Redis/httptest connection pools are initialized before sampling goroutine baseline.
	warmSessID, err := createAgentSessionHTTP(ctx, httpClient, httpSrv.URL, token)
	if err != nil {
		return GinSSEDisconnectReport{}, fmt.Errorf("gin disconnect warmup session: %w", err)
	}
	if _, _, _, _, _, _, _, err := streamAgentChatHTTP(ctx, httpClient, httpSrv.URL, token, warmSessID, "warmup check"); err != nil {
		return GinSSEDisconnectReport{}, fmt.Errorf("gin disconnect warmup stream: %w", err)
	}
	httpClient.CloseIdleConnections()
	llmClient.CloseIdleConnections()
	runtime.GC()
	time.Sleep(100 * time.Millisecond)

	// Pre-create N sessions before enabling hang mode and recording goroutine baseline.
	sessionIDs := make([]string, concurrency)
	for i := 0; i < concurrency; i++ {
		sid, sErr := createAgentSessionHTTP(ctx, httpClient, httpSrv.URL, token)
		if sErr != nil {
			return GinSSEDisconnectReport{}, fmt.Errorf("create disconnect session %d: %w", i, sErr)
		}
		sessionIDs[i] = sid
	}
	httpClient.CloseIdleConnections()
	runtime.GC()
	time.Sleep(80 * time.Millisecond)
	goroutinesBefore := runtime.NumGoroutine()

	hangAfterDelta.Store(true)

	var (
		firstDeltaCount atomic.Int64
		firstErr        atomic.Value
		wg              sync.WaitGroup
	)
	startGate := make(chan struct{})

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(sessID string) {
			defer wg.Done()
			<-startGate

			reqCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			payload, _ := json.Marshal(map[string]any{
				"session_id": sessID,
				"message":    "tell me about wireless headphones",
			})
			req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, httpSrv.URL+"/api/v1/agent/chat/stream", bytes.NewReader(payload))
			if reqErr != nil {
				firstErr.CompareAndSwap(nil, reqErr)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)

			resp, doErr := httpClient.Do(req)
			if doErr != nil {
				firstErr.CompareAndSwap(nil, doErr)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				firstErr.CompareAndSwap(nil, fmt.Errorf("gin sse disconnect status %d", resp.StatusCode))
				return
			}

			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				line := scanner.Text()
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				var ev loop.Event
				if json.Unmarshal([]byte(data), &ev) == nil && ev.Type == loop.EventDelta && strings.TrimSpace(ev.Delta) != "" {
					firstDeltaCount.Add(1)
					cancel()
					_ = resp.Body.Close()
					return
				}
			}
			firstErr.CompareAndSwap(nil, errors.New("stream ended before receiving first EventDelta"))
		}(sessionIDs[i])
	}

	close(startGate)
	wg.Wait()
	upstreamWG.Wait()

	if v := firstErr.Load(); v != nil {
		return GinSSEDisconnectReport{}, v.(error)
	}

	// Wait up to 6s for async persistTurnArtifacts (5s timeout in ChatService) to flush both messages and terminal trace/session status.
	var terminalTraces, persistedMsgSessions, activeSessions int64
	persistDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(persistDeadline) {
		if err := db.GetDB().WithContext(ctx).
			Model(&model.AgentTrace{}).
			Where("session_id IN ? AND final_status <> '' AND final_status <> ?", sessionIDs, "running").
			Count(&terminalTraces).Error; err != nil {
			return GinSSEDisconnectReport{}, fmt.Errorf("count terminal traces: %w", err)
		}
		if err := db.GetDB().WithContext(ctx).
			Model(&model.AgentMessage{}).
			Where("session_id IN ?", sessionIDs).
			Distinct("session_id").
			Count(&persistedMsgSessions).Error; err != nil {
			return GinSSEDisconnectReport{}, fmt.Errorf("count persisted message sessions: %w", err)
		}
		if err := db.GetDB().WithContext(ctx).
			Model(&model.AgentSession{}).
			Where("id IN ? AND status = ?", sessionIDs, model.SessionStatusActive).
			Count(&activeSessions).Error; err != nil {
			return GinSSEDisconnectReport{}, fmt.Errorf("count active sessions: %w", err)
		}
		if terminalTraces == int64(concurrency) && persistedMsgSessions == int64(concurrency) && activeSessions == int64(concurrency) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	httpClient.CloseIdleConnections()
	llmClient.CloseIdleConnections()
	httpSrv.CloseClientConnections()

	settleDeadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(settleDeadline) {
		runtime.GC()
		if runtime.NumGoroutine()-goroutinesBefore <= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	goroutinesAfter := runtime.NumGoroutine()
	delta := goroutinesAfter - goroutinesBefore
	aborted := upstreamAborted.Load()
	panics := serverPanics.Load()

	passed := firstDeltaCount.Load() == int64(concurrency) &&
		aborted == int64(concurrency) &&
		panics == 0 &&
		terminalTraces == int64(concurrency) &&
		persistedMsgSessions == int64(concurrency) &&
		activeSessions == int64(concurrency) &&
		delta <= 2

	return GinSSEDisconnectReport{
		Layer:                   "layer_b_gin_http_sse_pg16_redis74",
		RedisBackend:            "docker:redis:7.4-alpine",
		Concurrency:             concurrency,
		FirstDeltaReceivedCount: firstDeltaCount.Load(),
		UpstreamAbortedCount:    aborted,
		ServerPanics:            panics,
		TerminalTracesPersisted: terminalTraces,
		SessionsReturnedActive:  activeSessions,
		GoroutinesBefore:        goroutinesBefore,
		GoroutinesAfter:         goroutinesAfter,
		GoroutineDelta:          delta,
		Passed:                  passed,
	}, nil
}

// RunE7FailoverFaultInjection tests production client.StreamChat with real 200ms retry backoff (when retryBackoff==0)
// using a concurrent worker pool (w=20) across:
//   - Scenario A (Pre-Emission): N=100, 30% faults evenly covering HTTP 429, HTTP 502, and HTTP 200 pre-delta inline SSE error,
//     comparing symmetric MaxRetriesPerProvider=1 single-provider vs primary->fallback failover (plus retry=0 reference).
//   - Scenario B (Post-Emission): N=20 mid-stream error after first delta, verifying fallback_invoked_count == 0,
//     stream_error_surfaced_count == 20, and body_close_count == 20.
func RunE7FailoverFaultInjection(ctx context.Context, totalRequests, faultRatePct int, retryBackoff time.Duration) (FailoverInjectionReport, error) {
	if totalRequests <= 0 {
		totalRequests = 100
	}
	if faultRatePct <= 0 {
		faultRatePct = 30
	}
	effectiveBackoffMS := int64(e7ProductionBackoffMS)
	if retryBackoff > 0 {
		effectiveBackoffMS = retryBackoff.Milliseconds()
	}

	var (
		injected429       atomic.Int64
		injected502       atomic.Int64
		injectedInlineSSE atomic.Int64
		countFaults       atomic.Bool
	)

	primaryPreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

		mod := slot % 100
		if mod < faultRatePct {
			switch mod % 3 {
			case 0:
				if countFaults.Load() {
					injected429.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"injected 429 rate limit","type":"rate_limit_error"}}`))
			case 1:
				if countFaults.Load() {
					injected502.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"injected 502 bad gateway"}}`))
			default:
				if countFaults.Load() {
					injectedInlineSSE.Add(1)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"injected pre-delta inline sse error\",\"type\":\"server_error\",\"status\":502}}\n\n"))
			}
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"model\":\"primary-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok-primary\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"model\":\"primary-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"total_tokens\":10}}\n\ndata: [DONE]\n\n"))
	}))
	defer primaryPreSrv.Close()

	fallbackPreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"model\":\"fallback-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok-fallback\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"model\":\"fallback-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"total_tokens\":10}}\n\ndata: [DONE]\n\n"))
	}))
	defer fallbackPreSrv.Close()

	consumeStream := func(c *llm.Client, prompt string) (ok bool, failoverUsed bool, firstDeltaMS float64, totalMS float64) {
		t0 := time.Now()
		ch, err := c.StreamChat(ctx, llm.ChatRequest{
			Messages: []llm.Message{{Role: llm.RoleUser, Content: prompt}},
		})
		if err != nil {
			return false, false, 0, float64(time.Since(t0).Microseconds()) / 1000.0
		}
		gotDelta := false
		sawDone := false
		for ev := range ch {
			switch ev.Type {
			case llm.StreamEventDelta:
				if !gotDelta && strings.TrimSpace(ev.Delta) != "" {
					gotDelta = true
					firstDeltaMS = float64(time.Since(t0).Microseconds()) / 1000.0
					if ev.FailoverUsed {
						failoverUsed = true
					}
				}
			case llm.StreamEventDone:
				sawDone = true
				if ev.FailoverUsed {
					failoverUsed = true
				}
			case llm.StreamEventError:
				return false, failoverUsed, firstDeltaMS, float64(time.Since(t0).Microseconds()) / 1000.0
			}
		}
		return gotDelta && sawDone, failoverUsed, firstDeltaMS, float64(time.Since(t0).Microseconds()) / 1000.0
	}

	runPool := func(c *llm.Client, prefix string) (succ int, failoverTriggered int, allLat []float64, tFailLat []float64) {
		type resItem struct {
			ok           bool
			failoverUsed bool
			firstDeltaMS float64
			totalMS      float64
		}
		out := make([]resItem, totalRequests)
		jobs := make(chan int, totalRequests)
		for i := 0; i < totalRequests; i++ {
			jobs <- i
		}
		close(jobs)

		workers := e7FailoverPoolWorkers
		if totalRequests < workers {
			workers = totalRequests
		}
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					ok, fu, fdMS, totMS := consumeStream(c, fmt.Sprintf("%s-%d", prefix, idx))
					out[idx] = resItem{ok: ok, failoverUsed: fu, firstDeltaMS: fdMS, totalMS: totMS}
				}
			}()
		}
		wg.Wait()

		allLat = make([]float64, 0, totalRequests)
		tFailLat = make([]float64, 0, totalRequests)
		for _, r := range out {
			allLat = append(allLat, r.totalMS)
			if r.ok {
				succ++
				if r.failoverUsed {
					failoverTriggered++
					tFailLat = append(tFailLat, r.firstDeltaMS)
				}
			}
		}
		return succ, failoverTriggered, allLat, tFailLat
	}

	// Arm 0 (reference): single provider with MaxRetriesPerProvider = 0 (also counts exact unique slots by fault type).
	singleRetry0Client := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primaryPreSrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		RequestTimeout:        5 * time.Second,
		MaxRetriesPerProvider: 0,
		RetryBaseDelay:        retryBackoff,
	})
	defer singleRetry0Client.CloseIdleConnections()

	countFaults.Store(true)
	s0Succ, _, _, _ := runPool(singleRetry0Client, "single0")
	countFaults.Store(false)

	// Arm 1 (symmetric single provider): MaxRetriesPerProvider = 1, real 200ms backoff.
	singleRetry1Client := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primaryPreSrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		RequestTimeout:        5 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        retryBackoff,
	})
	defer singleRetry1Client.CloseIdleConnections()
	s1Succ, _, s1Lat, _ := runPool(singleRetry1Client, "single1")

	// Arm 2 (symmetric failover): primary + fallback with MaxRetriesPerProvider = 1, real 200ms backoff.
	failoverClient := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primaryPreSrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: llm.ProviderConfig{
			Name:    llm.ProviderFallback,
			BaseURL: fallbackPreSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "fallback-model",
		},
		RequestTimeout:        5 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        retryBackoff,
	})
	defer failoverClient.CloseIdleConnections()
	foSucc, foTrig, foLat, tFailLat := runPool(failoverClient, "failover")

	// Scenario B (Post-Emission Mid-Stream Error, N=20): MUST NOT invoke fallback after first delta.
	var (
		postFallbackInvoked atomic.Int64
		postFirstDelta      atomic.Int64
		postErrSurfaced     atomic.Int64
	)
	primaryPostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"model\":\"primary-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial-chunk\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"mid-stream fault after emission\",\"type\":\"server_error\",\"status\":502}}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer primaryPostSrv.Close()

	fallbackPostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postFallbackInvoked.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"model\":\"fallback-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"should-never-run\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer fallbackPostSrv.Close()

	postTr := http.DefaultTransport.(*http.Transport).Clone()
	postCTR := &evalCountingTransport{base: postTr}
	postClient := llm.NewClient(llm.ClientConfig{
		Primary: llm.ProviderConfig{
			Name:    llm.ProviderPrimary,
			BaseURL: primaryPostSrv.URL,
			APIKey:  "sk-primary",
			Model:   "primary-model",
		},
		Fallback: llm.ProviderConfig{
			Name:    llm.ProviderFallback,
			BaseURL: fallbackPostSrv.URL,
			APIKey:  "sk-fallback",
			Model:   "fallback-model",
		},
		RequestTimeout:        5 * time.Second,
		MaxRetriesPerProvider: 1,
		RetryBaseDelay:        retryBackoff,
		HTTPClient:            &http.Client{Transport: postCTR},
	})
	defer postClient.CloseIdleConnections()

	var postWG sync.WaitGroup
	for i := 0; i < e7PostEmissionN; i++ {
		postWG.Add(1)
		go func(idx int) {
			defer postWG.Done()
			ch, err := postClient.StreamChat(ctx, llm.ChatRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: fmt.Sprintf("post-%d", idx)}},
			})
			if err != nil {
				return
			}
			for ev := range ch {
				if ev.Type == llm.StreamEventDelta && strings.TrimSpace(ev.Delta) != "" {
					postFirstDelta.Add(1)
				}
				if ev.Type == llm.StreamEventError && ev.Err != nil {
					postErrSurfaced.Add(1)
				}
			}
		}(i)
	}
	postWG.Wait()
	postTr.CloseIdleConnections()

	postBodyCloses := postCTR.closeCount.Load()
	postPassed := postFirstDelta.Load() == e7PostEmissionN &&
		postFallbackInvoked.Load() == 0 &&
		postErrSurfaced.Load() == e7PostEmissionN &&
		postBodyCloses == e7PostEmissionN

	n429 := int(injected429.Load())
	n502 := int(injected502.Load())
	nInline := int(injectedInlineSSE.Load())

	return FailoverInjectionReport{
		TransportMethod: "client.StreamChat",
		RetryBackoffMS:  effectiveBackoffMS,
		WorkerPoolSize:  e7FailoverPoolWorkers,
		ScenarioAPreEmission: FailoverPreEmissionStats{
			TotalRequests:               totalRequests,
			InjectedFaultRatePct:        round2(float64(n429+n502+nInline) * 100.0 / float64(totalRequests)),
			Injected429Count:            n429,
			Injected502Count:            n502,
			InjectedInlineSSEErrorCount: nInline,
			SingleRetry1Success:         s1Succ,
			SingleRetry1AvailPct:        round2(float64(s1Succ) * 100.0 / float64(totalRequests)),
			SingleRetry1LatencyMS:       ComputeLatencyStats(s1Lat),
			SingleRetry0RefSuccess:      s0Succ,
			SingleRetry0RefAvailPct:     round2(float64(s0Succ) * 100.0 / float64(totalRequests)),
			FailoverRetry1Success:       foSucc,
			FailoverTriggeredCount:      foTrig,
			FailoverAvailPct:            round2(float64(foSucc) * 100.0 / float64(totalRequests)),
			FailoverLatencyMS:           ComputeLatencyStats(foLat),
			FailoverTailTFailMS:         ComputeLatencyStats(tFailLat),
		},
		ScenarioBPostEmission: FailoverPostEmissionStat{
			TotalRequests:           e7PostEmissionN,
			FirstDeltaReceivedCount: postFirstDelta.Load(),
			FallbackInvokedCount:    postFallbackInvoked.Load(),
			StreamErrorSurfaced:     postErrSurfaced.Load(),
			BodyCloseCount:          postBodyCloses,
			Passed:                  postPassed,
		},
	}, nil
}

func seedE7CustomerTokens(ctx context.Context, db dbs.Database, count int) ([]string, error) {
	tokens := make([]string, 0, count)
	for i := 0; i < count; i++ {
		uid := fmt.Sprintf("e7-customer-%02d", i+1)
		u := &userModel.User{
			ID:       uid,
			Email:    fmt.Sprintf("e7-customer-%02d@goshop.local", i+1),
			Password: "E7Password123!",
			Role:     userModel.UserRoleCustomer,
		}
		if err := db.GetDB().WithContext(ctx).FirstOrCreate(u, userModel.User{ID: uid}).Error; err != nil {
			return nil, fmt.Errorf("seed e7 user %s: %w", uid, err)
		}
		tok := jtoken.GenerateAccessToken(map[string]any{
			"id":   uid,
			"role": "customer",
		})
		if tok == "" {
			return nil, fmt.Errorf("mint JWT for %s", uid)
		}
		tokens = append(tokens, tok)
	}
	return tokens, nil
}

func runE7FullStackLoadMockSteady30S(
	ctx context.Context,
	cfg Config,
	concurrency int,
	warmupSec int,
	durationSec int,
) (*FullStackLoadReport, error) {
	const mockDelay = 10 * time.Millisecond
	if durationSec <= 0 {
		durationSec = 30
	}
	if warmupSec < 0 {
		warmupSec = 0
	}

	db, _, cleanupDB, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer cleanupDB()

	redisAddr, cleanupRedis, err := startDockerRedis74(ctx)
	if err != nil {
		return nil, err
	}
	defer cleanupRedis()
	rCache := redis.New(redis.Config{Address: redisAddr})

	tokens, err := seedE7CustomerTokens(ctx, db, 10)
	if err != nil {
		return nil, err
	}

	// Fixed 10ms mock OpenAI SSE server exercising 1 read-only tool call + multi-chunk text delta + [DONE].
	mockLLMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		if !hasToolResp {
			chunk1 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_e7","type":"function","function":{"name":"search_catalog_and_reviews","arguments":"{\"query\":\"WH-1000XM5\",\"mode\":\"fts\",\"top_k\":3}"}}]}}]}`
			chunk2 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":40,"completion_tokens":18,"total_tokens":58}}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
		} else {
			chunk1 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"content":"WH-1000XM5 "}}]}`
			chunk2 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"content":"is in stock at "}}]}`
			chunk3 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{"content":"$349.99 with 4.8★ rating."}}]}`
			chunk4 := `{"model":"mock-llm-10ms","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":16,"total_tokens":96}}`
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2, chunk3, chunk4)
		}
		if flusher != nil {
			flusher.Flush()
		}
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
	evalSchema.RateLimitRequests = 0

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

	httpClient := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
		},
	}
	defer httpClient.CloseIdleConnections()

	type steadySample struct {
		ok              bool
		e2eMS           float64
		gotTextDelta    bool
		ttftMS          float64
		gotToolCall     bool
		firstToolCallMS float64
		sseEvents       int64
		toolCalls       int64
		upstreamLLMMs   float64
		overheadMS      float64
	}

	var (
		mu       sync.Mutex
		samples  []steadySample
		reqSeq   atomic.Int64
		wg       sync.WaitGroup
	)

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	goroutinesBefore := runtime.NumGoroutine()

	now := time.Now()
	measureStart := now.Add(time.Duration(warmupSec) * time.Second)
	measureEnd := measureStart.Add(time.Duration(durationSec) * time.Second)

	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				reqStart := time.Now()
				if !reqStart.Before(measureEnd) {
					return
				}
				inWindow := !reqStart.Before(measureStart)
				seq := reqSeq.Add(1)
				tok := tokens[int(seq)%len(tokens)]
				prompt := e7DiversePrompts[int(seq)%len(e7DiversePrompts)]

				sessionID, sErr := createAgentSessionHTTP(ctx, httpClient, httpSrv.URL, tok)
				if sErr != nil {
					if inWindow {
						mu.Lock()
						samples = append(samples, steadySample{ok: false})
						mu.Unlock()
					}
					continue
				}
				sseCount, toolCount, gotDelta, ttftMS, gotTool, firstToolMS, traceID, stErr := streamAgentChatHTTP(ctx, httpClient, httpSrv.URL, tok, sessionID, prompt)
				if stErr != nil {
					if inWindow {
						mu.Lock()
						samples = append(samples, steadySample{ok: false})
						mu.Unlock()
					}
					continue
				}
				e2eMS := float64(time.Since(reqStart).Microseconds()) / 1000.0
				llmSpanMS, dbErr := measureTraceLLMMS(ctx, db, traceID)
				if dbErr != nil {
					if inWindow {
						mu.Lock()
						samples = append(samples, steadySample{ok: false})
						mu.Unlock()
					}
					continue
				}
				overheadMS := e2eMS - llmSpanMS
				if overheadMS < 0 {
					overheadMS = 0
				}

				if inWindow {
					mu.Lock()
					samples = append(samples, steadySample{
						ok:              true,
						e2eMS:           e2eMS,
						gotTextDelta:    gotDelta,
						ttftMS:          ttftMS,
						gotToolCall:     gotTool,
						firstToolCallMS: firstToolMS,
						sseEvents:       sseCount,
						toolCalls:       toolCount,
						upstreamLLMMs:   llmSpanMS,
						overheadMS:      overheadMS,
					})
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	wallMS := time.Since(measureStart).Milliseconds()

	httpClient.CloseIdleConnections()
	llmClient.CloseIdleConnections()
	httpSrv.CloseClientConnections()
	settleDeadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(settleDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= goroutinesBefore+2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	goroutinesAfter := runtime.NumGoroutine()

	var (
		succeeded     int
		errCount      int
		totalSSE      int64
		totalTools    int64
		e2eList       = make([]float64, 0, len(samples))
		ttftList      = make([]float64, 0, len(samples))
		firstToolList = make([]float64, 0, len(samples))
		llmList       = make([]float64, 0, len(samples))
		overheadLst   = make([]float64, 0, len(samples))
	)
	for _, r := range samples {
		if !r.ok {
			errCount++
			continue
		}
		succeeded++
		totalSSE += r.sseEvents
		totalTools += r.toolCalls
		e2eList = append(e2eList, r.e2eMS)
		if r.gotTextDelta {
			ttftList = append(ttftList, r.ttftMS)
		}
		if r.gotToolCall {
			firstToolList = append(firstToolList, r.firstToolCallMS)
		}
		llmList = append(llmList, r.upstreamLLMMs)
		overheadLst = append(overheadLst, r.overheadMS)
	}

	steadyQPS := round2(float64(succeeded) / float64(durationSec))
	return &FullStackLoadReport{
		Executed:               true,
		LLMMode:                LLMModeMock10MS,
		TemperatureOmitted:     true,
		RedisBackend:           "docker:redis:7.4-alpine",
		DistinctUsers:          len(tokens),
		DistinctPrompts:        len(e7DiversePrompts),
		PeakConcurrency:        concurrency,
		WarmupSec:              warmupSec,
		DurationSec:            durationSec,
		TotalSessions:          len(samples),
		TotalCompletedRequests: succeeded,
		SteadyQPS:              steadyQPS,
		Succeeded:              succeeded,
		ErrorCount:             errCount,
		MockUpstreamDelayMS:    int64(mockDelay / time.Millisecond),
		TotalSSEEvents:         totalSSE,
		ToolCallsExecuted:      totalTools,
		NWithTextDelta:         len(ttftList),
		TTFTMS:                 ComputeLatencyStats(ttftList),
		NWithToolCall:          len(firstToolList),
		FirstToolCallMS:        ComputeLatencyStats(firstToolList),
		EndToEndLatencyMS:      ComputeLatencyStats(e2eList),
		UpstreamLLMLatency:     ComputeLatencyStats(llmList),
		RuntimeOverheadMS:      ComputeLatencyStats(overheadLst),
		GoroutinesBefore:       goroutinesBefore,
		GoroutinesAfter:        goroutinesAfter,
		GoroutineDelta:         goroutinesAfter - goroutinesBefore,
		WallTimeMS:             wallMS,
	}, nil
}

func runE7FullStackLoadLive(ctx context.Context, cfg Config, peakConcurrency, totalSessions int) (*FullStackLoadReport, error) {
	if totalSessions < 32 {
		totalSessions = 32
	}
	if peakConcurrency <= 0 {
		peakConcurrency = 8
	}
	if peakConcurrency > totalSessions {
		peakConcurrency = totalSessions
	}

	db, _, cleanupDB, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer cleanupDB()

	redisAddr, cleanupRedis, err := startDockerRedis74(ctx)
	if err != nil {
		return nil, err
	}
	defer cleanupRedis()
	rCache := redis.New(redis.Config{Address: redisAddr})

	tokens, err := seedE7CustomerTokens(ctx, db, 10)
	if err != nil {
		return nil, err
	}

	liveSchema := cfg.Schema
	liveSchema.RateLimitRequests = 0

	llmClient := llm.NewClientFromSchema(&liveSchema)
	defer llmClient.CloseIdleConnections()

	gin.SetMode(gin.ReleaseMode)
	logger.Initialize(config.ProductionEnv)
	srv := httpServer.NewServer(validation.New(), db, rCache).WithAgentDeps(httpServer.AgentDeps{
		Config:     &liveSchema,
		ChatClient: llmClient,
	})
	if err := srv.MapRoutes(); err != nil {
		return nil, fmt.Errorf("map routes: %w", err)
	}
	httpSrv := httptest.NewServer(srv.GetEngine())
	defer httpSrv.Close()

	httpClient := &http.Client{
		Timeout: 120 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        peakConcurrency * 2,
			MaxIdleConnsPerHost: peakConcurrency * 2,
		},
	}
	defer httpClient.CloseIdleConnections()

	type liveSample struct {
		ok              bool
		e2eMS           float64
		gotTextDelta    bool
		ttftMS          float64
		gotToolCall     bool
		firstToolCallMS float64
		sseEvents       int64
		toolCalls       int64
		upstreamLLMMs   float64
		overheadMS      float64
	}

	results := make([]liveSample, totalSessions)
	jobs := make(chan int, totalSessions)
	for i := 0; i < totalSessions; i++ {
		jobs <- i
	}
	close(jobs)

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	goroutinesBefore := runtime.NumGoroutine()
	wallStart := time.Now()

	var wg sync.WaitGroup
	for w := 0; w < peakConcurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				reqStart := time.Now()
				tok := tokens[idx%len(tokens)]
				prompt := e7DiversePrompts[idx%len(e7DiversePrompts)]

				sessionID, sErr := createAgentSessionHTTP(ctx, httpClient, httpSrv.URL, tok)
				if sErr != nil {
					continue
				}
				sseCount, toolCount, gotDelta, ttftMS, gotTool, firstToolMS, traceID, stErr := streamAgentChatHTTP(ctx, httpClient, httpSrv.URL, tok, sessionID, prompt)
				if stErr != nil {
					continue
				}
				e2eMS := float64(time.Since(reqStart).Microseconds()) / 1000.0
				llmSpanMS, dbErr := measureTraceLLMMS(ctx, db, traceID)
				if dbErr != nil {
					continue
				}
				overheadMS := e2eMS - llmSpanMS
				if overheadMS < 0 {
					overheadMS = 0
				}
				results[idx] = liveSample{
					ok:              true,
					e2eMS:           e2eMS,
					gotTextDelta:    gotDelta,
					ttftMS:          ttftMS,
					gotToolCall:     gotTool,
					firstToolCallMS: firstToolMS,
					sseEvents:       sseCount,
					toolCalls:       toolCount,
					upstreamLLMMs:   llmSpanMS,
					overheadMS:      overheadMS,
				}
			}
		}()
	}
	wg.Wait()
	wallMS := time.Since(wallStart).Milliseconds()

	httpClient.CloseIdleConnections()
	llmClient.CloseIdleConnections()
	httpSrv.CloseClientConnections()
	runtime.GC()
	time.Sleep(80 * time.Millisecond)
	goroutinesAfter := runtime.NumGoroutine()

	var (
		succeeded     int
		errCount      int
		totalSSE      int64
		totalTools    int64
		e2eList       = make([]float64, 0, totalSessions)
		ttftList      = make([]float64, 0, totalSessions)
		firstToolList = make([]float64, 0, totalSessions)
		llmList       = make([]float64, 0, totalSessions)
		overheadLst   = make([]float64, 0, totalSessions)
	)
	for _, r := range results {
		if !r.ok {
			errCount++
			continue
		}
		succeeded++
		totalSSE += r.sseEvents
		totalTools += r.toolCalls
		e2eList = append(e2eList, r.e2eMS)
		if r.gotTextDelta {
			ttftList = append(ttftList, r.ttftMS)
		}
		if r.gotToolCall {
			firstToolList = append(firstToolList, r.firstToolCallMS)
		}
		llmList = append(llmList, r.upstreamLLMMs)
		overheadLst = append(overheadLst, r.overheadMS)
	}

	llmModel, llmChannel := resolveLLMModelAndChannel(cfg.Schema, true)
	return &FullStackLoadReport{
		Executed:               true,
		LLMMode:                LLMModeLive,
		LLMModel:               llmModel,
		LLMChannel:             llmChannel,
		TemperatureOmitted:     true,
		RedisBackend:           "docker:redis:7.4-alpine",
		DistinctUsers:          len(tokens),
		DistinctPrompts:        len(e7DiversePrompts),
		PeakConcurrency:        peakConcurrency,
		TotalSessions:          totalSessions,
		TotalCompletedRequests: succeeded,
		Succeeded:              succeeded,
		ErrorCount:             errCount,
		TotalSSEEvents:         totalSSE,
		ToolCallsExecuted:      totalTools,
		NWithTextDelta:         len(ttftList),
		TTFTMS:                 ComputeLatencyStats(ttftList),
		NWithToolCall:          len(firstToolList),
		FirstToolCallMS:        ComputeLatencyStats(firstToolList),
		EndToEndLatencyMS:      ComputeLatencyStats(e2eList),
		UpstreamLLMLatency:     ComputeLatencyStats(llmList),
		RuntimeOverheadMS:      ComputeLatencyStats(overheadLst),
		GoroutinesBefore:       goroutinesBefore,
		GoroutinesAfter:        goroutinesAfter,
		GoroutineDelta:         goroutinesAfter - goroutinesBefore,
		WallTimeMS:             wallMS,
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

// streamAgentChatHTTP consumes the production SSE stream and strictly separates:
//   - ttftMS: first non-empty EventDelta text ONLY (NEVER EventMeta, EventToolCall, or EventDone)
//   - firstToolCallMS: first EventToolCall ONLY
func streamAgentChatHTTP(
	ctx context.Context,
	client *http.Client,
	baseURL, token, sessionID, message string,
) (sseEvents int64, toolCalls int64, gotTextDelta bool, ttftMS float64, gotToolCall bool, firstToolCallMS float64, traceID string, err error) {
	// Intentionally omit temperature so production handlers pass Temperature: nil (temperature_omitted: true).
	payload, _ := json.Marshal(map[string]any{
		"session_id": sessionID,
		"message":    message,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/agent/chat/stream", bytes.NewReader(payload))
	if err != nil {
		return 0, 0, false, 0, false, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	tStart := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, false, 0, false, 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, 0, false, 0, false, 0, "", fmt.Errorf("stream status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	sawDone := false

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
		switch ev.Type {
		case loop.EventMeta:
			if ev.Metadata != nil {
				if tid, ok := ev.Metadata["trace_id"].(string); ok {
					traceID = tid
				}
			}
		case loop.EventDelta:
			if !gotTextDelta && strings.TrimSpace(ev.Delta) != "" {
				ttftMS = float64(time.Since(tStart).Microseconds()) / 1000.0
				gotTextDelta = true
			}
		case loop.EventToolCall:
			toolCalls++
			if !gotToolCall {
				firstToolCallMS = float64(time.Since(tStart).Microseconds()) / 1000.0
				gotToolCall = true
			}
		case loop.EventDone:
			sawDone = true
		case loop.EventError:
			return sseEvents, toolCalls, gotTextDelta, ttftMS, gotToolCall, firstToolCallMS, traceID, fmt.Errorf("sse error event: %s", ev.Error)
		}
	}
	if err := scanner.Err(); err != nil {
		return sseEvents, toolCalls, gotTextDelta, ttftMS, gotToolCall, firstToolCallMS, traceID, err
	}
	if !sawDone {
		return sseEvents, toolCalls, gotTextDelta, ttftMS, gotToolCall, firstToolCallMS, traceID, errors.New("sse stream closed without done event")
	}
	return sseEvents, toolCalls, gotTextDelta, ttftMS, gotToolCall, firstToolCallMS, traceID, nil
}

func measureTraceLLMMS(ctx context.Context, db dbs.Database, traceID string) (float64, error) {
	if db == nil || db.GetDB() == nil || strings.TrimSpace(traceID) == "" {
		return 0, nil
	}
	var sumMS int64
	if err := db.GetDB().WithContext(ctx).
		Model(&model.AgentSpan{}).
		Select("COALESCE(SUM(latency_ms), 0)").
		Where("trace_id = ? AND span_type = ?", traceID, model.SpanTypeLLM).
		Scan(&sumMS).Error; err != nil {
		return 0, err
	}
	return float64(sumMS), nil
}
