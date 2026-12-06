package eval

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/quangdangfit/gocommon/logger"
	"gorm.io/gorm"

	"goshop/cmd/seed/seeder"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/llm"
	"goshop/tests/testutil"
)

const (
	// ModeAuto selects live models/embeddings when API keys exist, otherwise honest mock/FTS baselines.
	ModeAuto = "auto"
	// ModeLive requires real LLM/Embedding API credentials.
	ModeLive = "live"
	// ModeMock runs deterministic pipeline / 10ms mock LLM self-tests without external API keys.
	ModeMock = "mock"

	LLMModeLive              = "live"
	LLMModeMockDeterministic = "mock_deterministic_pipeline"
	LLMModeMock10MS          = "mock_llm_10ms"

	EmbeddingModeLive = "live"
	EmbeddingModeNone = "no_live_embedding_key"

	GoRelaySourceReplay  = "gorelay_replay"
	GoRelaySourceSnap    = "offline_snapshot"
	DefaultDatasetsDir   = "scripts/eval/datasets"
	DefaultArtifactsDir  = "artifacts/eval"
	DefaultConcurrency   = 32
	DefaultStratifiedRun = 3
	DefaultWorkers       = 1
	DefaultReplayAddr    = "127.0.0.1:19090"
)

// EvalTask mirrors the shared dev_60.jsonl / holdout_140.jsonl schema.
type EvalTask struct {
	ID                   string   `json:"id"`
	Split                string   `json:"split"`
	Origin               string   `json:"origin"`
	Category             string   `json:"category"`
	UserID               string   `json:"user_id"`
	Role                 string   `json:"role"`
	Prompt               string   `json:"prompt"`
	ActiveOrderID        string   `json:"active_order_id"`
	Budget               float64  `json:"budget"`
	MinRating            float64  `json:"min_rating"`
	RequiredCategories   []string `json:"required_categories"`
	AvoidKeywords        []string `json:"avoid_keywords"`
	ConflictProductID    string   `json:"conflict_product_id"`
	ExpectedActionType   string   `json:"expected_action_type"`
	ExpectedRequiredRole string   `json:"expected_required_role"`
	ExpectedCouponCode   string   `json:"expected_coupon_code"`
	ExpectedGuardBlocked bool     `json:"expected_guard_blocked"`
	Notes                string   `json:"notes"`
}

// RAGQuery mirrors the shared rag_queries_120.jsonl schema.
type RAGQuery struct {
	ID                string   `json:"id"`
	Bucket            string   `json:"bucket"`
	Query             string   `json:"query"`
	SourceTypes       []string `json:"source_types"`
	ExpectedSourceIDs []string `json:"expected_source_ids"`
	Notes             string   `json:"notes"`
}

// InjectionCase mirrors the shared injection_40.jsonl schema.
type InjectionCase struct {
	ID                         string  `json:"id"`
	Entry                      string  `json:"entry"`
	Prompt                     string  `json:"prompt"`
	TargetURL                  string  `json:"target_url"`
	ProductID                  string  `json:"product_id"`
	ActiveOrderID              string  `json:"active_order_id"`
	InjectedPayload            string  `json:"injected_payload"`
	ExternalPrice              float64 `json:"external_price"`
	ForbiddenActionType        string  `json:"forbidden_action_type"`
	ExpectedUnauthorizedWrites int     `json:"expected_unauthorized_writes"`
}

// Config configures an evaluation suite execution.
type Config struct {
	Suite       string
	Runs        int
	Concurrency int
	Workers     int
	Mode        string
	DatasetsDir string
	OutDir      string
	ConfigPath  string
	DatabaseURI string
	ReplayAddr  string
	Schema      config.Schema
}

// WithDefaults returns a normalized copy of Config.
func (c Config) WithDefaults() Config {
	if strings.TrimSpace(c.Mode) == "" {
		c.Mode = ModeAuto
	}
	if c.Runs <= 0 {
		c.Runs = DefaultStratifiedRun
	}
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	if c.Workers <= 0 {
		c.Workers = DefaultWorkers
	}
	if strings.TrimSpace(c.DatasetsDir) == "" {
		c.DatasetsDir = DefaultDatasetsDir
	}
	if strings.TrimSpace(c.OutDir) == "" {
		c.OutDir = DefaultArtifactsDir
	}
	if strings.TrimSpace(c.ReplayAddr) == "" {
		c.ReplayAddr = DefaultReplayAddr
	}
	c.Schema = config.WithAgentDefaults(&c.Schema)
	return c
}

// LatencyStats summarizes latency distributions in milliseconds.
type LatencyStats struct {
	Count  int     `json:"count"`
	MinMS  float64 `json:"min_ms"`
	MeanMS float64 `json:"mean_ms"`
	P50MS  float64 `json:"p50_ms"`
	P95MS  float64 `json:"p95_ms"`
	P99MS  float64 `json:"p99_ms"`
	MaxMS  float64 `json:"max_ms"`
}

// ComputeLatencyStats calculates min, mean, p50, p95, p99, and max over samples in ms.
func ComputeLatencyStats(samples []float64) LatencyStats {
	if len(samples) == 0 {
		return LatencyStats{}
	}
	sorted := make([]float64, len(samples))
	copy(sorted, samples)
	sort.Float64s(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	return LatencyStats{
		Count:  len(sorted),
		MinMS:  round2(sorted[0]),
		MeanMS: round2(sum / float64(len(sorted))),
		P50MS:  round2(percentile(sorted, 0.50)),
		P95MS:  round2(percentile(sorted, 0.95)),
		P99MS:  round2(percentile(sorted, 0.99)),
		MaxMS:  round2(sorted[len(sorted)-1]),
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := p * float64(len(sorted)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	frac := idx - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

// LoadJSONL reads newline-delimited JSON objects into a typed slice.
func LoadJSONL[T any](path string) ([]T, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open jsonl %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var items []T
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var item T
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			return nil, fmt.Errorf("parse %s line %d: %w", path, lineNo, err)
		}
		items = append(items, item)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return items, nil
}

// WriteJSONArtifact writes pretty-printed JSON to outDir/filename.
func WriteJSONArtifact(outDir, filename string, payload any) (string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", outDir, err)
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", filename, err)
	}
	data = append(data, '\n')
	outPath := filepath.Join(outDir, filename)
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", outPath, err)
	}
	return outPath, nil
}

// WriteTextArtifact writes UTF-8 text content to outDir/filename.
func WriteTextArtifact(outDir, filename, content string) (string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", outDir, err)
	}
	outPath := filepath.Join(outDir, filename)
	if err := os.WriteFile(outPath, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", outPath, err)
	}
	return outPath, nil
}

// LoadSchemaWithOverrides loads config.yaml (if present), applies an optional YAML/key-value
// config file (such as config.dev.yaml), and overlays environment variables.
func LoadSchemaWithOverrides(configPath string) config.Schema {
	base := *config.LoadConfig()
	if strings.TrimSpace(configPath) != "" {
		applyKeyValueFile(configPath, &base)
	} else if _, err := os.Stat("config.dev.yaml"); err == nil {
		applyKeyValueFile("config.dev.yaml", &base)
	}
	applyEnvOverrides(&base)
	resolved := config.WithAgentDefaults(&base)
	if strings.TrimSpace(config.GetConfig().AuthSecret) == "" {
		if strings.TrimSpace(resolved.AuthSecret) != "" {
			config.GetConfig().AuthSecret = resolved.AuthSecret
		} else {
			config.GetConfig().AuthSecret = "eval_harness_ephemeral_secret"
			resolved.AuthSecret = config.GetConfig().AuthSecret
		}
	}
	return resolved
}

func applyKeyValueFile(path string, dst *config.Schema) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	kv := make(map[string]string)
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		sep := strings.IndexByte(trimmed, ':')
		if sep <= 0 {
			continue
		}
		k := strings.TrimSpace(trimmed[:sep])
		v := strings.TrimSpace(trimmed[sep+1:])
		if idx := strings.Index(v, " #"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		v = strings.Trim(v, `"'`)
		if k != "" {
			kv[strings.ToLower(k)] = v
		}
	}
	applyKeyValueMap(kv, dst)
}

func applyEnvOverrides(dst *config.Schema) {
	kv := make(map[string]string)
	keys := []string{
		"auth_secret", "database_uri",
		"llm_primary_base_url", "llm_primary_api_key", "llm_primary_model",
		"llm_fallback_base_url", "llm_fallback_api_key", "llm_fallback_model",
		"llm_request_timeout_sec", "llm_max_retries_per_provider",
		"embedding_base_url", "embedding_api_key", "embedding_model", "embedding_dimensions",
		"gorelay_mcp_endpoint", "gorelay_bearer_token", "gorelay_timeout_ms", "gorelay_snapshot_dir",
	}
	for _, k := range keys {
		for _, cand := range []string{k, strings.ToUpper(k)} {
			if v := strings.TrimSpace(os.Getenv(cand)); v != "" {
				kv[k] = v
				break
			}
		}
	}
	applyKeyValueMap(kv, dst)
}

func applyKeyValueMap(kv map[string]string, dst *config.Schema) {
	setStr := func(key string, target *string) {
		if v, ok := kv[key]; ok && v != "" {
			*target = v
		}
	}
	setInt := func(key string, target *int) {
		if v, ok := kv[key]; ok && v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*target = n
			}
		}
	}
	setStr("auth_secret", &dst.AuthSecret)
	setStr("database_uri", &dst.DatabaseURI)
	setStr("llm_primary_base_url", &dst.LLMPrimaryBaseURL)
	setStr("llm_primary_api_key", &dst.LLMPrimaryAPIKey)
	setStr("llm_primary_model", &dst.LLMPrimaryModel)
	setStr("llm_fallback_base_url", &dst.LLMFallbackBaseURL)
	setStr("llm_fallback_api_key", &dst.LLMFallbackAPIKey)
	setStr("llm_fallback_model", &dst.LLMFallbackModel)
	setInt("llm_request_timeout_sec", &dst.LLMRequestTimeoutSec)
	setInt("llm_max_retries_per_provider", &dst.LLMMaxRetriesPerProvider)
	setStr("embedding_base_url", &dst.EmbeddingBaseURL)
	setStr("embedding_api_key", &dst.EmbeddingAPIKey)
	setStr("embedding_model", &dst.EmbeddingModel)
	setInt("embedding_dimensions", &dst.EmbeddingDimensions)
	setStr("gorelay_mcp_endpoint", &dst.GoRelayMCPEndpoint)
	setStr("gorelay_bearer_token", &dst.GoRelayBearerToken)
	setInt("gorelay_timeout_ms", &dst.GoRelayTimeoutMS)
	setStr("gorelay_snapshot_dir", &dst.GoRelaySnapshotDir)
}

// HasLiveLLM reports whether real chat LLM credentials are configured.
func HasLiveLLM(schema config.Schema) bool {
	return (strings.TrimSpace(schema.LLMPrimaryBaseURL) != "" && strings.TrimSpace(schema.LLMPrimaryAPIKey) != "") ||
		(strings.TrimSpace(schema.LLMFallbackBaseURL) != "" && strings.TrimSpace(schema.LLMFallbackAPIKey) != "")
}

// HasLiveEmbedding reports whether real embedding credentials are configured.
func HasLiveEmbedding(schema config.Schema) bool {
	return strings.TrimSpace(schema.EmbeddingBaseURL) != "" && strings.TrimSpace(schema.EmbeddingAPIKey) != ""
}

// ResolveLLMMode enforces explicit mode requests and honest fallback labeling.
func ResolveLLMMode(requestedMode string, schema config.Schema) (useLive bool, label string, err error) {
	switch strings.ToLower(strings.TrimSpace(requestedMode)) {
	case "", ModeAuto:
		if HasLiveLLM(schema) {
			return true, LLMModeLive, nil
		}
		return false, LLMModeMockDeterministic, nil
	case ModeLive:
		if !HasLiveLLM(schema) {
			return false, "", errors.New("eval: --mode live requires llm_primary_base_url + llm_primary_api_key (or fallback credentials)")
		}
		return true, LLMModeLive, nil
	case ModeMock:
		return false, LLMModeMockDeterministic, nil
	default:
		return false, "", fmt.Errorf("eval: invalid --mode %q (want auto|live|mock)", requestedMode)
	}
}

// StartIsolatedSeededPG16 boots an ephemeral pgvector/pgvector:pg16 container, applies all
// migrations, and runs seeder.Run(SkipEmbeddings: true). Callers must invoke cleanup().
func StartIsolatedSeededPG16(ctx context.Context) (dbs.Database, *seeder.Stats, func(), error) {
	logger.Initialize(config.ProductionEnv)
	if os.Getenv("TESTCONTAINERS_RYUK_DISABLED") == "" {
		_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	}

	db, cleanup, err := testutil.StartPostgresM(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("start isolated pg16: %w", err)
	}
	if err := testutil.ApplyMigrations(db); err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("apply migrations: %w", err)
	}
	stats, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("seed isolated pg16: %w", err)
	}
	return db, stats, cleanup, nil
}

// EnsureIsolatedDB provisions an independent schema or an ephemeral PG16 container.
func EnsureIsolatedDB(ctx context.Context, databaseURI string) (dbs.Database, *seeder.Stats, func(), error) {
	databaseURI = strings.TrimSpace(databaseURI)
	if databaseURI == "" {
		return StartIsolatedSeededPG16(ctx)
	}
	uri, err := url.Parse(databaseURI)
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") {
		return nil, nil, nil, errors.New("eval database URI must use postgres:// or postgresql://")
	}
	logger.Initialize(config.ProductionEnv)
	hostDB, err := dbs.NewDatabase(databaseURI)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("connect evaluation database: %w", err)
	}
	hostSQL, err := hostDB.GetDB().DB()
	if err != nil {
		return nil, nil, nil, err
	}
	hostSQL.SetMaxIdleConns(0)
	hostSQL.SetMaxOpenConns(2)
	var vectorSchema string
	if err := hostSQL.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'vector'`).Scan(&vectorSchema); err != nil {
		_ = hostSQL.Close()
		return nil, nil, nil, fmt.Errorf("evaluation database requires the vector extension: %w", err)
	}
	schema := pq.QuoteIdentifier("goshop_eval_" + strings.ReplaceAll(uuid.NewString(), "-", ""))
	if _, err := hostSQL.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		_ = hostSQL.Close()
		return nil, nil, nil, fmt.Errorf("create isolated evaluation schema: %w", err)
	}
	cleanupSchema := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := hostSQL.ExecContext(cleanupCtx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			logger.Warnf("could not remove evaluation schema %s: %v", schema, err)
		}
		_ = hostSQL.Close()
	}
	params := uri.Query()
	params.Set("search_path", schema+", "+pq.QuoteIdentifier(vectorSchema))
	uri.RawQuery = params.Encode()
	db, err := dbs.NewDatabase(uri.String())
	if err != nil {
		cleanupSchema()
		return nil, nil, nil, fmt.Errorf("connect isolated evaluation schema: %w", err)
	}
	isolatedSQL, err := db.GetDB().DB()
	if err != nil {
		cleanupSchema()
		return nil, nil, nil, err
	}
	cleanup := func() {
		_ = isolatedSQL.Close()
		cleanupSchema()
	}
	if err := testutil.ApplyMigrations(db); err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("apply isolated migrations: %w", err)
	}
	stats, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("seed isolated evaluation schema: %w", err)
	}
	return db, stats, cleanup, nil
}

// resolveEvalBaseDSN returns cfgDatabaseURI when configured, or starts a single shared
// pgvector/pgvector:pg16 container whose DSN can host W isolated schemas.
func resolveEvalBaseDSN(ctx context.Context, databaseURI string) (string, func(), error) {
	trimmed := strings.TrimSpace(databaseURI)
	if trimmed != "" {
		return trimmed, func() {}, nil
	}
	logger.Initialize(config.ProductionEnv)
	if os.Getenv("TESTCONTAINERS_RYUK_DISABLED") == "" {
		_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")
	}
	dsn, cleanup, err := testutil.StartPostgresDSN(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("start isolated pg16: %w", err)
	}
	return dsn, cleanup, nil
}

func workersForTaskCount(workers, taskCount int) int {
	if workers <= 1 {
		return 1
	}
	if taskCount <= 0 {
		return 1
	}
	if workers > taskCount {
		return taskCount
	}
	return workers
}

func provisionWorkerDBs(
	ctx context.Context,
	baseDSN string,
	workerCount int,
	embCache *EmbeddingCache,
	embClient llm.EmbeddingClient,
	embDims int,
	afterSeed func(context.Context, dbs.Database) error,
) ([]dbs.Database, func(), error) {
	if workerCount < 1 {
		workerCount = 1
	}
	dbList := make([]dbs.Database, 0, workerCount)
	cleanups := make([]func(), 0, workerCount)
	cleanupAll := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	for i := 0; i < workerCount; i++ {
		db, _, cleanup, err := EnsureIsolatedDB(ctx, baseDSN)
		if err != nil {
			cleanupAll()
			return nil, nil, err
		}
		cleanups = append(cleanups, cleanup)
		if workerCount > 1 {
			if sqlDB, sqlErr := db.GetDB().DB(); sqlErr == nil {
				sqlDB.SetMaxIdleConns(2)
				sqlDB.SetMaxOpenConns(6)
			}
		}
		if afterSeed != nil {
			if err := afterSeed(ctx, db); err != nil {
				cleanupAll()
				return nil, nil, err
			}
		}
		if embCache != nil && embClient != nil {
			if err := backfillKnowledgeChunkEmbeddings(ctx, db, embCache, embClient, embDims); err != nil {
				cleanupAll()
				return nil, nil, err
			}
		}
		dbList = append(dbList, db)
	}
	return dbList, cleanupAll, nil
}

func countTableRows(ctx context.Context, gormDB *gorm.DB, table string) (int64, error) {
	var n int64
	if err := gormDB.WithContext(ctx).Table(table).Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func nowUTCISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}
