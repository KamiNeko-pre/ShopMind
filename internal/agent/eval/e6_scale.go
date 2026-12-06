package eval

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"goshop/internal/agent/rag"
	"goshop/pkg/llm"
)

const (
	DefaultScaleRows     = 50000
	e6ScaleSynthSeed     = uint64(20261206)
	e6BeforeFTSFixCommit = "4b7a8ed2b827f067226e0bda4faeceff0f0d2137"
)

// E6ScaleReport captures the 50,000-row PG16 native HNSW + GIN execution plan & latency scaling benchmark.
// Synthetic recall/hit/MRR metrics are intentionally omitted per v5 hard protocol.
type E6ScaleReport struct {
	Experiment                string                   `json:"experiment"`
	CodeCommit                string                   `json:"code_commit"`
	BeforeFTSFixCommit        string                   `json:"before_fts_fix_commit"`
	AfterFTSFixCommit         string                   `json:"after_fts_fix_commit"`
	GeneratedAt               string                   `json:"generated_at_utc"`
	CommandArgs               []string                 `json:"command_args"`
	InvalidObservations       int                      `json:"invalid_observations"`
	DatasetPath               string                   `json:"dataset_path"`
	TargetRows                int                      `json:"target_rows"`
	SyntheticSeed             uint64                   `json:"synthetic_seed"`
	SyntheticVocabularyPolicy string                   `json:"synthetic_vocabulary_policy"`
	WarmupPasses              int                      `json:"warmup_passes"`
	RecallMetricsOmittedNote  string                   `json:"recall_metrics_omitted_note"`
	BaseSeededChunks          int                      `json:"base_seeded_chunks"`
	FinalKnowledgeChunks      int                      `json:"final_knowledge_chunks"`
	DistinctEmbeddings        int                      `json:"distinct_embeddings"`
	DistinctTSVectors         int                      `json:"distinct_tsvectors"`
	EmbeddingModel            string                   `json:"embedding_model"`
	EmbeddingDimensions       int                      `json:"embedding_dimensions"`
	HNSWEfSearch              int                      `json:"hnsw_ef_search"`
	BulkInsertTimeMS          float64                  `json:"bulk_insert_time_ms"`
	HNSWBuildTimeMS           float64                  `json:"hnsw_build_time_ms"`
	AnalyzeTimeMS             float64                  `json:"analyze_time_ms"`
	ExplainComparison         E6ScaleExplainStats      `json:"explain_comparison"`
	FTSBeforeAfterComparison  E6ScaleFTSFixComparison  `json:"fts_before_after_comparison"`
	QueryCount                int                      `json:"query_count"`
	BucketCounts              map[string]int           `json:"bucket_counts"`
	DBOnlyLatency             E6ScaleBranchLatency     `json:"db_only_latency"`
	EndToEndWithEmbedding     E6ScaleBranchLatency     `json:"end_to_end_with_embedding"`
	ExplainArtifactPath       string                   `json:"explain_artifact_path"`
}

// E6ScaleExplainStats records verbatim PG16 EXPLAIN (ANALYZE, BUFFERS) timings and buffers
// with real production predicates (WHERE deleted_at IS NULL AND source_type IN (...)).
type E6ScaleExplainStats struct {
	PredicateFilter         string  `json:"predicate_filter"`
	VectorSampleQuery       string  `json:"vector_sample_query"`
	FTSSampleQuery          string  `json:"fts_sample_query"`
	SeqScanExecutionMS      float64 `json:"seqscan_execution_ms"`
	SeqScanSharedHit        int64   `json:"seqscan_shared_hit"`
	SeqScanSharedRead       int64   `json:"seqscan_shared_read"`
	SeqScanPlanNode         string  `json:"seqscan_plan_node"`
	HNSWExecutionMS         float64 `json:"hnsw_execution_ms"`
	HNSWSharedHit           int64   `json:"hnsw_shared_hit"`
	HNSWSharedRead          int64   `json:"hnsw_shared_read"`
	HNSWNativeIndexSelected bool    `json:"hnsw_native_index_selected"`
	HNSWPlanNode            string  `json:"hnsw_plan_node"`
	SeqScanOverHNSWSpeedup  float64 `json:"seqscan_over_hnsw_speedup"`
	FTSBeforeExecutionMS    float64 `json:"fts_before_4b7a8ed_execution_ms"`
	FTSBeforePlanNode       string  `json:"fts_before_4b7a8ed_plan_node"`
	FTSBeforeGINRows        int64   `json:"fts_before_4b7a8ed_gin_rows"`
	FTSExecutionMS          float64 `json:"fts_execution_ms"`
	FTSSharedHit            int64   `json:"fts_shared_hit"`
	FTSSharedRead           int64   `json:"fts_shared_read"`
	GINNativeIndexSelected  bool    `json:"gin_native_index_selected"`
	FTSPlanNode             string  `json:"fts_plan_node"`
	FTSAfterGINRows         int64   `json:"fts_after_gin_rows"`
}

// E6ScaleFTSFixComparison compares 4b7a8ed (OR + ts_rank_cd) vs current production FTS (selective conjunction + ts_rank + OR fallback)
// on the exact same warmed 50k snapshot and exact same 60 stratified queries.
type E6ScaleFTSFixComparison struct {
	BeforeCommit               string               `json:"before_commit"`
	AfterCommit                string               `json:"after_commit"`
	Before4b7a8ed              E6ScaleFTSVariant    `json:"before_4b7a8ed_or_ts_rank_cd"`
	AfterCurrentProduction     E6ScaleFTSVariant    `json:"after_current_selective_ts_rank"`
	OverallP95SpeedupRatio     float64              `json:"overall_p95_speedup_ratio"`
	ReviewBucketP95Speedup     float64              `json:"review_bucket_p95_speedup_ratio"`
	AvgGINRowsReductionRatio   float64              `json:"avg_gin_rows_reduction_ratio"`
}

// E6ScaleFTSVariant summarizes FTS DB-only latency and GIN candidate row statistics for one SQL implementation.
type E6ScaleFTSVariant struct {
	SQLStrategy         string                  `json:"sql_strategy"`
	QueryCount          int                     `json:"query_count"`
	SelectiveHitQueries int                     `json:"selective_hit_queries,omitempty"`
	ORFallbackQueries   int                     `json:"or_fallback_queries,omitempty"`
	NonEmptyResultCount int                     `json:"non_empty_result_count"`
	AvgGINCandidateRows float64                 `json:"avg_gin_candidate_rows"`
	MaxGINCandidateRows int64                   `json:"max_gin_candidate_rows"`
	DBOnlyLatencyMS     LatencyStats            `json:"db_only_latency_ms"`
	ByBucketLatencyMS   map[string]LatencyStats `json:"by_bucket_latency_ms"`
}

// E6ScaleBranchLatency holds pure latency scaling statistics across Pure Vector, Pure FTS, and Hybrid RRF.
type E6ScaleBranchLatency struct {
	PureVector *E6ScaleLatencyBranch `json:"pure_vector"`
	PureFTS    *E6ScaleLatencyBranch `json:"pure_fts"`
	HybridRRF  *E6ScaleLatencyBranch `json:"hybrid_rrf"`
}

// E6ScaleLatencyBranch records query latency only (no synthetic recall fields).
type E6ScaleLatencyBranch struct {
	Mode              string                  `json:"mode"`
	QueryCount        int                     `json:"query_count"`
	LatencyMS         LatencyStats            `json:"latency_ms"`
	ByBucketLatencyMS map[string]LatencyStats `json:"by_bucket_latency_ms"`
}

type baseScaleChunk struct {
	ID           string
	SourceType   string
	SourceID     string
	ProductID    sql.NullString
	SKUCode      string
	Title        string
	Content      string
	SearchText   string
	MetadataJSON string
	Embedding    []float32
}

type recordingEmbedder struct {
	inner rag.Embedder
	mu    sync.Mutex
	cache map[string][]float32
}

func (e *recordingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vec, err := e.inner.Embed(ctx, text)
	if err != nil {
		return nil, err
	}
	cp := make([]float32, len(vec))
	copy(cp, vec)
	e.mu.Lock()
	e.cache[text] = cp
	e.mu.Unlock()
	return vec, nil
}

type cachedVectorEmbedder struct {
	vecs map[string][]float32
}

func (e *cachedVectorEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	vec, ok := e.vecs[text]
	if !ok {
		return nil, fmt.Errorf("missing precomputed query vector for %q", text)
	}
	return vec, nil
}

// RunE6Scale executes the 50,000-row PG16 native HNSW + GIN execution plan & latency scaling benchmark.
func RunE6Scale(ctx context.Context, cfg Config, scaleRows int) (*E6ScaleReport, error) {
	cfg = cfg.WithDefaults()
	if scaleRows <= 0 {
		scaleRows = DefaultScaleRows
	}
	if !HasLiveEmbedding(cfg.Schema) {
		return nil, fmt.Errorf("eval e6-scale-50k requires live embedding configuration (embedding_base_url + embedding_api_key)")
	}

	datasetPath := filepath.Join(cfg.DatasetsDir, "rag_queries_120.jsonl")
	allQueries, err := LoadJSONL[RAGQuery](datasetPath)
	if err != nil {
		return nil, fmt.Errorf("load rag dataset: %w", err)
	}
	queries, bucketCounts := selectStratifiedScaleQueries(allQueries, 20)
	if len(queries) == 0 {
		return nil, fmt.Errorf("no stratified queries selected from %s", datasetPath)
	}

	db, stats, cleanup, err := EnsureIsolatedDB(ctx, cfg.DatabaseURI)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	sqlDB, err := db.GetDB().DB()
	if err != nil {
		return nil, fmt.Errorf("resolve sql.DB: %w", err)
	}

	dims := cfg.Schema.EmbeddingDimensions
	if dims <= 0 {
		dims = rag.EmbeddingDimension
	}

	embClient := llm.NewEmbeddingClientFromSchema(&cfg.Schema)
	defer embClient.CloseIdleConnections()

	if err := populateLiveChunkEmbeddings(ctx, sqlDB, embClient, dims); err != nil {
		return nil, fmt.Errorf("populate base live chunk embeddings: %w", err)
	}

	baseChunks, err := loadBaseScaleChunks(ctx, sqlDB, dims)
	if err != nil {
		return nil, fmt.Errorf("load base chunks: %w", err)
	}
	if len(baseChunks) == 0 {
		return nil, fmt.Errorf("base knowledge_chunks is empty")
	}

	// Drop HNSW index before bulk insert, rebuild after all rows are loaded, and measure build time.
	if _, err := sqlDB.ExecContext(ctx, "DROP INDEX IF EXISTS idx_knowledge_chunks_embedding_hnsw"); err != nil {
		return nil, fmt.Errorf("drop hnsw index before bulk load: %w", err)
	}

	bulkStart := time.Now()
	if scaleRows > len(baseChunks) {
		if err := bulkInsertDiverseScaledChunks(ctx, sqlDB, baseChunks, scaleRows-len(baseChunks), dims, e6ScaleSynthSeed); err != nil {
			return nil, fmt.Errorf("bulk insert diverse scaled chunks: %w", err)
		}
	}
	bulkInsertMS := round2(float64(time.Since(bulkStart).Microseconds()) / 1000.0)

	hnswBuildStart := time.Now()
	if _, err := sqlDB.ExecContext(ctx, `
		CREATE INDEX idx_knowledge_chunks_embedding_hnsw
		    ON knowledge_chunks USING hnsw (embedding vector_cosine_ops)
		    WITH (m = 16, ef_construction = 64)
		    WHERE embedding IS NOT NULL AND deleted_at IS NULL
	`); err != nil {
		return nil, fmt.Errorf("create hnsw index: %w", err)
	}
	hnswBuildMS := round2(float64(time.Since(hnswBuildStart).Microseconds()) / 1000.0)

	analyzeStart := time.Now()
	if _, err := sqlDB.ExecContext(ctx, "VACUUM ANALYZE knowledge_chunks"); err != nil {
		return nil, fmt.Errorf("vacuum analyze knowledge_chunks: %w", err)
	}
	analyzeMS := round2(float64(time.Since(analyzeStart).Microseconds()) / 1000.0)

	var finalCount, distinctVecs, distinctTSVs int
	if err := sqlDB.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT embedding::text), COUNT(DISTINCT tsv::text)
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
	`).Scan(&finalCount, &distinctVecs, &distinctTSVs); err != nil {
		return nil, fmt.Errorf("count scaled knowledge_chunks: %w", err)
	}

	liveEmb := &recordingEmbedder{
		inner: &liveRAGEmbedder{client: embClient},
		cache: make(map[string][]float32, len(queries)+4),
	}

	retrieverCfg := rag.RetrieverConfig{
		VectorTopK:          cfg.Schema.RAGVectorTopK,
		FTSTopK:             cfg.Schema.RAGFTSTopK,
		FinalTopK:           cfg.Schema.RAGFinalTopK,
		RRFK:                cfg.Schema.RAGRRFK,
		HNSWEfSearch:        cfg.Schema.RAGHNSWEfSearch,
		EmbeddingDimensions: dims,
	}
	liveRetriever := rag.NewRetriever(db, liveEmb, retrieverCfg)

	// Perform 2 complete warmup passes across all 60 queries BEFORE EXPLAIN and BEFORE latency collection.
	const warmupPasses = 2
	for pass := 0; pass < warmupPasses; pass++ {
		for _, q := range queries {
			if _, _, wErr := liveRetriever.HybridSearch(ctx, q.Query, rag.SearchOptions{
				Mode:        rag.ModeHybrid,
				SourceTypes: q.SourceTypes,
			}); wErr != nil {
				return nil, fmt.Errorf("scale warmup pass %d query %s: %w", pass, q.ID, wErr)
			}
		}
	}

	// Pick realistic review_pros_cons query for FTS/Vector EXPLAIN (with real WHERE deleted_at IS NULL AND source_type IN ('product','review')).
	// Prefer a review_pros_cons query whose selective TSQuery returns >0 rows so EXPLAIN reflects an actual non-empty selective hit (and never hides an OR fallback).
	vectorSampleQuery := queries[0].Query
	ftsSampleQuery := queries[0].Query
	firstReviewQuery := ""
	for _, q := range queries {
		if q.Bucket != "review_pros_cons" || len(rag.TokenizeQuery(q.Query)) == 0 {
			continue
		}
		if firstReviewQuery == "" {
			firstReviewQuery = q.Query
		}
		sel := rag.BuildSelectiveTSQuery(q.Query)
		if sel == "" {
			continue
		}
		var cnt int64
		if qErr := sqlDB.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM knowledge_chunks
			WHERE deleted_at IS NULL
			  AND source_type IN ('product', 'review')
			  AND tsv @@ to_tsquery('simple', $1)
		`, sel).Scan(&cnt); qErr == nil && cnt > 0 {
			vectorSampleQuery = q.Query
			ftsSampleQuery = q.Query
			break
		}
	}
	if ftsSampleQuery == queries[0].Query && firstReviewQuery != "" {
		vectorSampleQuery = firstReviewQuery
		ftsSampleQuery = firstReviewQuery
	}

	cachedEmb := &cachedVectorEmbedder{vecs: liveEmb.cache}
	explainText, explainStats, err := runPG16ScaleExplainSuite(
		ctx,
		sqlDB,
		vectorSampleQuery,
		ftsSampleQuery,
		cfg.Schema.RAGHNSWEfSearch,
		dims,
		finalCount,
		cachedEmb,
	)
	if err != nil {
		return nil, fmt.Errorf("run pg16 scale explain suite: %w", err)
	}
	explainPath, err := WriteTextArtifact(cfg.OutDir, "e6_scale_50k_explain.txt", explainText)
	if err != nil {
		return nil, err
	}

	// Measure controlled before (4b7a8ed OR + ts_rank_cd) vs after (current selective + ts_rank + OR fallback) on the EXACT same 50k snapshot & 60 queries.
	ftsBeforeAfter, err := measureFTSBeforeAfterOn50k(ctx, sqlDB, queries, cfg.Schema.RAGFTSTopK)
	if err != nil {
		return nil, fmt.Errorf("measure before/after FTS on 50k: %w", err)
	}

	// 1) Pure PG DB-only latency scaling (interleaved (i%3) branch rotation with pre-embedded real 512d vectors).
	cachedRetriever := rag.NewRetriever(db, cachedEmb, retrieverCfg)
	dbVec, dbFTS, dbHybrid, err := evaluateScaleLatencyInterleaved(ctx, cachedRetriever, queries)
	if err != nil {
		return nil, fmt.Errorf("db_only latency scaling: %w", err)
	}

	// 2) End-to-end (live local CPU embedding + PG16 DB) latency scaling (interleaved (i%3)).
	e2eVec, e2eFTS, e2eHybrid, err := evaluateScaleLatencyInterleaved(ctx, liveRetriever, queries)
	if err != nil {
		return nil, fmt.Errorf("e2e latency scaling: %w", err)
	}

	commit := currentGitCommit()
	ftsBeforeAfter.BeforeCommit = e6BeforeFTSFixCommit
	ftsBeforeAfter.AfterCommit = commit

	report := &E6ScaleReport{
		Experiment:                "E6_Scale_50k_PG16_HNSW_GIN_Plan_And_Latency",
		CodeCommit:                commit,
		BeforeFTSFixCommit:        e6BeforeFTSFixCommit,
		AfterFTSFixCommit:         commit,
		GeneratedAt:               nowUTCISO(),
		CommandArgs:               append([]string(nil), os.Args...),
		InvalidObservations:       0,
		DatasetPath:               datasetPath,
		TargetRows:                scaleRows,
		SyntheticSeed:             e6ScaleSynthSeed,
		SyntheticVocabularyPolicy: "534 real seeded base chunks + 49,466 diverse-vocabulary synthetic chunks (25% product / 70% review / 5% coupon) generated deterministically via SplitMix64 without verbatim 93x text cloning",
		WarmupPasses:              warmupPasses,
		RecallMetricsOmittedNote:  "Synthetic 50k recall/hit/MRR metrics are omitted by hard protocol; accuracy/recall is measured solely on the real 534-chunk corpus in E6.",
		BaseSeededChunks:          stats.KnowledgeChunksUpserted,
		FinalKnowledgeChunks:      finalCount,
		DistinctEmbeddings:        distinctVecs,
		DistinctTSVectors:         distinctTSVs,
		EmbeddingModel:            cfg.Schema.EmbeddingModel,
		EmbeddingDimensions:       dims,
		HNSWEfSearch:              cfg.Schema.RAGHNSWEfSearch,
		BulkInsertTimeMS:          bulkInsertMS,
		HNSWBuildTimeMS:           hnswBuildMS,
		AnalyzeTimeMS:             analyzeMS,
		ExplainComparison:         explainStats,
		FTSBeforeAfterComparison:  ftsBeforeAfter,
		QueryCount:                len(queries),
		BucketCounts:              bucketCounts,
		DBOnlyLatency: E6ScaleBranchLatency{
			PureVector: dbVec,
			PureFTS:    dbFTS,
			HybridRRF:  dbHybrid,
		},
		EndToEndWithEmbedding: E6ScaleBranchLatency{
			PureVector: e2eVec,
			PureFTS:    e2eFTS,
			HybridRRF:  e2eHybrid,
		},
		ExplainArtifactPath: filepath.ToSlash(explainPath),
	}

	if _, err := WriteJSONArtifact(cfg.OutDir, "e6_scale_50k.json", report); err != nil {
		return nil, err
	}
	return report, nil
}

type scaleLatencyAcc struct {
	mode     rag.SearchMode
	all      []float64
	byBucket map[string][]float64
}

func newScaleLatencyAcc(mode rag.SearchMode, capN int) *scaleLatencyAcc {
	return &scaleLatencyAcc{
		mode:     mode,
		all:      make([]float64, 0, capN),
		byBucket: make(map[string][]float64),
	}
}

func (a *scaleLatencyAcc) add(bucket string, ms float64) {
	if bucket == "" {
		bucket = "default"
	}
	a.all = append(a.all, ms)
	a.byBucket[bucket] = append(a.byBucket[bucket], ms)
}

func (a *scaleLatencyAcc) finish() *E6ScaleLatencyBranch {
	bStats := make(map[string]LatencyStats, len(a.byBucket))
	for k, vals := range a.byBucket {
		bStats[k] = ComputeLatencyStats(vals)
	}
	return &E6ScaleLatencyBranch{
		Mode:              string(a.mode),
		QueryCount:        len(a.all),
		LatencyMS:         ComputeLatencyStats(a.all),
		ByBucketLatencyMS: bStats,
	}
}

func evaluateScaleLatencyInterleaved(
	ctx context.Context,
	retriever *rag.Retriever,
	queries []RAGQuery,
) (vecRes, ftsRes, hybRes *E6ScaleLatencyBranch, err error) {
	vecAcc := newScaleLatencyAcc(rag.ModeVector, len(queries))
	ftsAcc := newScaleLatencyAcc(rag.ModeFTS, len(queries))
	hybAcc := newScaleLatencyAcc(rag.ModeHybrid, len(queries))

	orders := [3][3]rag.SearchMode{
		{rag.ModeVector, rag.ModeFTS, rag.ModeHybrid},
		{rag.ModeFTS, rag.ModeHybrid, rag.ModeVector},
		{rag.ModeHybrid, rag.ModeVector, rag.ModeFTS},
	}

	for i, q := range queries {
		for _, mode := range orders[i%3] {
			t0 := time.Now()
			_, metrics, sErr := retriever.HybridSearch(ctx, q.Query, rag.SearchOptions{
				Mode:        mode,
				SourceTypes: q.SourceTypes,
			})
			if sErr != nil {
				return nil, nil, nil, fmt.Errorf("scale query %s (%s): %w", q.ID, mode, sErr)
			}
			if mode == rag.ModeHybrid && metrics.VectorSkipped {
				return nil, nil, nil, fmt.Errorf("scale query %s (%s): vector retrieval skipped", q.ID, mode)
			}
			ms := float64(time.Since(t0).Microseconds()) / 1000.0
			switch mode {
			case rag.ModeVector:
				vecAcc.add(q.Bucket, ms)
			case rag.ModeFTS:
				ftsAcc.add(q.Bucket, ms)
			case rag.ModeHybrid:
				hybAcc.add(q.Bucket, ms)
			}
		}
	}
	return vecAcc.finish(), ftsAcc.finish(), hybAcc.finish(), nil
}

func buildFTSSQLForEval(rankFunc string, sourceTypes []string) (string, bool) {
	var b strings.Builder
	b.WriteString("SELECT id, ")
	b.WriteString(rankFunc)
	b.WriteString("('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score FROM knowledge_chunks WHERE deleted_at IS NULL")
	if len(sourceTypes) > 0 {
		b.WriteString(" AND source_type IN (")
		for i := range sourceTypes {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(fmt.Sprintf("$%d", i+2))
		}
		b.WriteString(")")
	}
	b.WriteString(" AND tsv @@ to_tsquery('simple', $1)")
	includeCouponFilter := len(sourceTypes) == 0
	for _, st := range sourceTypes {
		if st == "coupon" {
			includeCouponFilter = true
			break
		}
	}
	if includeCouponFilter {
		b.WriteString(explainCouponAvailabilityFilter)
	}
	b.WriteString(fmt.Sprintf(" ORDER BY fts_score DESC, id ASC LIMIT $%d", len(sourceTypes)+2))
	return b.String(), includeCouponFilter
}

func measureFTSBeforeAfterOn50k(
	ctx context.Context,
	sqlDB *sql.DB,
	queries []RAGQuery,
	limit int,
) (E6ScaleFTSFixComparison, error) {
	if limit <= 0 {
		limit = rag.DefaultFTSTopK
	}
	beforeAcc := newScaleLatencyAcc(rag.ModeFTS, len(queries))
	afterAcc := newScaleLatencyAcc(rag.ModeFTS, len(queries))

	var (
		beforeRowsSum, beforeRowsMax int64
		afterRowsSum, afterRowsMax   int64
		beforeNonEmpty               int
		afterNonEmpty                int
		selectiveHits                int
		orFallbacks                  int
	)

	execCount := func(sqlText string, tsQuery string, sourceTypes []string) (int, float64, error) {
		args := make([]any, 0, len(sourceTypes)+2)
		args = append(args, tsQuery)
		for _, st := range sourceTypes {
			args = append(args, st)
		}
		args = append(args, limit)
		t0 := time.Now()
		rows, err := sqlDB.QueryContext(ctx, sqlText, args...)
		if err != nil {
			return 0, 0, err
		}
		cnt := 0
		for rows.Next() {
			var id string
			var score float64
			if err := rows.Scan(&id, &score); err != nil {
				_ = rows.Close()
				return 0, 0, err
			}
			cnt++
		}
		err = rows.Err()
		_ = rows.Close()
		return cnt, float64(time.Since(t0).Microseconds()) / 1000.0, err
	}

	explainGINRows := func(sqlText string, tsQuery string, sourceTypes []string) (int64, error) {
		args := make([]any, 0, len(sourceTypes)+2)
		args = append(args, tsQuery)
		for _, st := range sourceTypes {
			args = append(args, st)
		}
		args = append(args, limit)
		lines, err := queryExplainLines(ctx, sqlDB, "EXPLAIN (ANALYZE, BUFFERS) "+sqlText, args...)
		if err != nil {
			return 0, err
		}
		return parseExplainGINCandidateRows(lines), nil
	}

	for i, q := range queries {
		tokens := rag.TokenizeQuery(q.Query)
		if len(tokens) == 0 {
			continue
		}
		orTSQ := strings.Join(tokens, " | ")
		selTSQ := rag.BuildSelectiveTSQuery(q.Query)

		beforeSQL, _ := buildFTSSQLForEval("ts_rank_cd", q.SourceTypes)
		afterSQL, _ := buildFTSSQLForEval("ts_rank", q.SourceTypes)

		// Alternate execution order per query (i%2) to eliminate cache ordering bias.
		runBefore := func() error {
			cnt, ms, err := execCount(beforeSQL, orTSQ, q.SourceTypes)
			if err != nil {
				return fmt.Errorf("before FTS query %s: %w", q.ID, err)
			}
			beforeAcc.add(q.Bucket, ms)
			if cnt > 0 {
				beforeNonEmpty++
			}
			ginRows, err := explainGINRows(beforeSQL, orTSQ, q.SourceTypes)
			if err != nil {
				return fmt.Errorf("before FTS explain %s: %w", q.ID, err)
			}
			beforeRowsSum += ginRows
			if ginRows > beforeRowsMax {
				beforeRowsMax = ginRows
			}
			return nil
		}

		runAfter := func() error {
			t0 := time.Now()
			usedTSQ := orTSQ
			cnt := 0
			if selTSQ != "" && selTSQ != orTSQ {
				c, _, err := execCount(afterSQL, selTSQ, q.SourceTypes)
				if err != nil {
					return fmt.Errorf("after selective FTS query %s: %w", q.ID, err)
				}
				if c > 0 {
					cnt = c
					usedTSQ = selTSQ
					selectiveHits++
				} else {
					c2, _, err := execCount(afterSQL, orTSQ, q.SourceTypes)
					if err != nil {
						return fmt.Errorf("after fallback FTS query %s: %w", q.ID, err)
					}
					cnt = c2
					usedTSQ = orTSQ
					orFallbacks++
				}
			} else {
				c, _, err := execCount(afterSQL, orTSQ, q.SourceTypes)
				if err != nil {
					return fmt.Errorf("after OR FTS query %s: %w", q.ID, err)
				}
				cnt = c
				usedTSQ = orTSQ
				orFallbacks++
			}
			ms := float64(time.Since(t0).Microseconds()) / 1000.0
			afterAcc.add(q.Bucket, ms)
			if cnt > 0 {
				afterNonEmpty++
			}
			ginRows, err := explainGINRows(afterSQL, usedTSQ, q.SourceTypes)
			if err != nil {
				return fmt.Errorf("after FTS explain %s: %w", q.ID, err)
			}
			afterRowsSum += ginRows
			if ginRows > afterRowsMax {
				afterRowsMax = ginRows
			}
			return nil
		}

		if i%2 == 0 {
			if err := runBefore(); err != nil {
				return E6ScaleFTSFixComparison{}, err
			}
			if err := runAfter(); err != nil {
				return E6ScaleFTSFixComparison{}, err
			}
		} else {
			if err := runAfter(); err != nil {
				return E6ScaleFTSFixComparison{}, err
			}
			if err := runBefore(); err != nil {
				return E6ScaleFTSFixComparison{}, err
			}
		}
	}

	bFinish := beforeAcc.finish()
	aFinish := afterAcc.finish()
	bCount := float64(bFinish.QueryCount)
	if bCount == 0 {
		bCount = 1
	}
	aCount := float64(aFinish.QueryCount)
	if aCount == 0 {
		aCount = 1
	}
	bAvgRows := round2(float64(beforeRowsSum) / bCount)
	aAvgRows := round2(float64(afterRowsSum) / aCount)

	overallSpeedup := 0.0
	if aFinish.LatencyMS.P95MS > 0 {
		overallSpeedup = round2(bFinish.LatencyMS.P95MS / aFinish.LatencyMS.P95MS)
	}
	reviewSpeedup := 0.0
	if bRev, ok1 := bFinish.ByBucketLatencyMS["review_pros_cons"]; ok1 {
		if aRev, ok2 := aFinish.ByBucketLatencyMS["review_pros_cons"]; ok2 && aRev.P95MS > 0 {
			reviewSpeedup = round2(bRev.P95MS / aRev.P95MS)
		}
	}
	rowsReduction := 0.0
	if aAvgRows > 0 {
		rowsReduction = round2(bAvgRows / aAvgRows)
	}

	return E6ScaleFTSFixComparison{
		Before4b7a8ed: E6ScaleFTSVariant{
			SQLStrategy:         "OR all tokens + ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, q)",
			QueryCount:          bFinish.QueryCount,
			NonEmptyResultCount: beforeNonEmpty,
			AvgGINCandidateRows: bAvgRows,
			MaxGINCandidateRows: beforeRowsMax,
			DBOnlyLatencyMS:     bFinish.LatencyMS,
			ByBucketLatencyMS:   bFinish.ByBucketLatencyMS,
		},
		AfterCurrentProduction: E6ScaleFTSVariant{
			SQLStrategy:         "BuildSelectiveTSQuery (alphanumeric SKU or 3-char Han bigram conjunctions) + ts_rank + OR fallback on 0 hits",
			QueryCount:          aFinish.QueryCount,
			SelectiveHitQueries: selectiveHits,
			ORFallbackQueries:   orFallbacks,
			NonEmptyResultCount: afterNonEmpty,
			AvgGINCandidateRows: aAvgRows,
			MaxGINCandidateRows: afterRowsMax,
			DBOnlyLatencyMS:     aFinish.LatencyMS,
			ByBucketLatencyMS:   aFinish.ByBucketLatencyMS,
		},
		OverallP95SpeedupRatio:   overallSpeedup,
		ReviewBucketP95Speedup:   reviewSpeedup,
		AvgGINRowsReductionRatio: rowsReduction,
	}, nil
}

func selectStratifiedScaleQueries(all []RAGQuery, perBucket int) ([]RAGQuery, map[string]int) {
	byBucket := make(map[string][]RAGQuery)
	bucketOrder := []string{"sku_code", "review_pros_cons", "coupon_rules"}
	for _, q := range all {
		byBucket[q.Bucket] = append(byBucket[q.Bucket], q)
	}
	var selected []RAGQuery
	counts := make(map[string]int, len(bucketOrder))
	for _, b := range bucketOrder {
		items := byBucket[b]
		if len(items) == 0 {
			continue
		}
		take := perBucket
		if take > len(items) {
			take = len(items)
		}
		for i := 0; i < take; i++ {
			idx := (i * len(items)) / take
			selected = append(selected, items[idx])
			counts[b]++
		}
	}
	return selected, counts
}

func loadBaseScaleChunks(ctx context.Context, sqlDB *sql.DB, dims int) ([]baseScaleChunk, error) {
	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, source_type, source_id, product_id, sku_code, title, content, search_text, metadata_json::text, embedding::text
		FROM knowledge_chunks
		WHERE deleted_at IS NULL AND embedding IS NOT NULL
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []baseScaleChunk
	for rows.Next() {
		var item baseScaleChunk
		var vecText string
		if err := rows.Scan(
			&item.ID,
			&item.SourceType,
			&item.SourceID,
			&item.ProductID,
			&item.SKUCode,
			&item.Title,
			&item.Content,
			&item.SearchText,
			&item.MetadataJSON,
			&vecText,
		); err != nil {
			return nil, err
		}
		vec, err := parsePGVectorText(vecText, dims)
		if err != nil {
			return nil, fmt.Errorf("parse embedding for %s: %w", item.ID, err)
		}
		item.Embedding = vec
		out = append(out, item)
	}
	return out, rows.Err()
}

func parsePGVectorText(text string, dims int) ([]float32, error) {
	trimmed := strings.TrimSpace(text)
	trimmed = strings.TrimPrefix(trimmed, "[")
	trimmed = strings.TrimSuffix(trimmed, "]")
	if trimmed == "" {
		return nil, fmt.Errorf("empty vector string")
	}
	parts := strings.Split(trimmed, ",")
	if dims > 0 && len(parts) != dims {
		return nil, fmt.Errorf("vector dim %d != expected %d", len(parts), dims)
	}
	vec := make([]float32, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, err
		}
		vec[i] = float32(v)
	}
	return vec, nil
}

// bulkInsertDiverseScaledChunks inserts extraRows synthetic knowledge_chunks with genuinely diverse
// Chinese/English e-commerce vocabulary (not 93x clones of the 534 base texts) so GIN posting lists
// and HNSW graph structure reflect realistic 50k-row selectivity.
func bulkInsertDiverseScaledChunks(
	ctx context.Context,
	sqlDB *sql.DB,
	base []baseScaleChunk,
	extraRows int,
	dims int,
	seed uint64,
) error {
	brands := []string{
		"星澜", "极光", "青禾", "云帆", "墨羽", "白鹿", "森屿", "北辰", "晨汐", "岚山",
		"跃动", "知行", "澄明", "清风", "远航", "微光", "筑梦", "凌霄", "栖木", "素简",
		"Aurora", "Nordic", "Vertex", "Lumen", "Kestrel", "Solis", "Vanguard", "Terra", "Cobalt", "Apex",
	}
	categories := []string{
		"蓝牙耳机", "机械键盘", "人体工学椅", "便携咖啡机", "静音加湿器", "护眼台灯", "电动牙刷", "轻量跑鞋", "露营帐篷", "保温随行杯",
		"空气炸锅", "高速吹风机", "折叠晾衣架", "智能体脂秤", "防晒冰丝衣", "双肩通勤包", "恒温烧水壶", "颈椎按摩仪", "投影仪", "无线吸尘器",
		"平底不粘锅", "乳胶记忆枕", "运动筋膜枪", "手持挂烫机", "桌面理线盒", "户外冲锋衣", "硅胶烘焙垫", "陶瓷茶具组", "儿童益智拼图", "全谷物燕麦",
	}
	specs := []string{
		"低延迟传输", "长效续航", "食品级内胆", "航空级铝材", "可拆卸水箱", "无极调光", "防滑缓震底", "双频降噪", "超轻碳纤", "静音直流电机",
		"防水透气膜", "快拆结构", "恒温控湿", "磁吸充电仓", "高密度海绵", "耐磨防泼水", "一键自清洁", "多档位调节", "低蓝光护眼", "折叠省空间",
	}
	pros := []string{
		"做工精细无毛刺", "日常通勤佩戴舒适", "安装简单十分钟搞定", "噪音控制很出色", "材质厚实没有异味",
		"温控准确受热均匀", "续航一周不用频充", "包装严实物流很快", "性价比在同档突出", "外观简约百搭桌面",
		"清洗方便不藏污垢", "支撑力足久坐不累", "手感清脆回弹利落", "容量适中满足一家人", "按键灵敏老人也易上手",
	}
	cons := []string{
		"高档位风噪略明显", "说明书字号偏小", "配色选择相对保守", "机身稍微有点偏重", "配件收纳袋需另购",
		"初回使用略有新机味", "电源线长度刚好够用", "亮面外壳容易留指纹", "深色款略显沾灰", "大促期间发货稍慢",
		"底座占桌面面积略大", "满载运行外壳微热", "低电量提示音偏轻", "边缘弧度手感一般", "APP配网偶发重试",
	}
	scenarios := []string{
		"居家办公", "宿舍自习", "周末露营", "出差高铁", "健身房夜跑", "早起手冲", "亲子互动", "冬季保暖", "夏季防暑", "厨房备餐",
	}
	regions := []string{"华东仓", "华南仓", "华北仓", "西南仓", "华中仓", "西北仓", "东北仓", "保税仓"}
	couponThemes := []string{
		"春季焕新专享", "会员周末加码", "跨品类满减礼遇", "家电以旧换新补贴", "户外踏青限时券",
		"母婴囤货阶梯券", "书香阅读立减券", "运动装备满额直降", "居家清洁组合券", "数码配件叠享券",
	}

	const batchSize = 500
	const txRows = 10000

	for txStart := 0; txStart < extraRows; txStart += txRows {
		txEnd := txStart + txRows
		if txEnd > extraRows {
			txEnd = extraRows
		}

		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}

		for start := txStart; start < txEnd; start += batchSize {
			end := start + batchSize
			if end > txEnd {
				end = txEnd
			}
			count := end - start

			var qb strings.Builder
			args := make([]any, 0, count*10)
			qb.WriteString(`INSERT INTO knowledge_chunks (id, source_type, source_id, product_id, sku_code, title, content, search_text, embedding, metadata_json) VALUES `)

			for idx := 0; idx < count; idx++ {
				globalIdx := uint64(start + idx + 1)
				r1 := splitMix64(seed ^ (globalIdx * 0x9e3779b97f4a7c15))
				r2 := splitMix64(r1 ^ 0xbf58476d1ce4e5b9)
				r3 := splitMix64(r2 ^ 0x94d049bb133111eb)

				// Realistic corpus mix: 25% product, 70% review, 5% coupon.
				slot := int(globalIdx % 20)
				var sourceType, sourceID, skuCode, title, content, searchText, metaJSON string
				skuCode = fmt.Sprintf("SC%05d", globalIdx)

				brand := brands[int(r1%uint64(len(brands)))]
				cat := categories[int((r1>>16)%uint64(len(categories)))]
				spec1 := specs[int(r2%uint64(len(specs)))]
				spec2 := specs[int((r2>>16)%uint64(len(specs)))]
				pro := pros[int(r3%uint64(len(pros)))]
				con := cons[int((r3>>16)%uint64(len(cons)))]
				scene := scenarios[int((r3>>32)%uint64(len(scenarios)))]
				region := regions[int((r1>>32)%uint64(len(regions)))]
				series := fmt.Sprintf("M%d", 100+int((r2>>32)%899))

				switch {
				case slot < 5:
					sourceType = "product"
					sourceID = fmt.Sprintf("synth-prod-%05d", globalIdx)
					title = fmt.Sprintf("%s %s %s (%s)", brand, cat, series, skuCode)
					content = fmt.Sprintf("%s %s 主打%s与%s，适合%s，%s直发。", brand, cat, spec1, spec2, scene, region)
					searchText = rag.BuildSearchText(title, content)
					metaJSON = fmt.Sprintf(`{"synthetic":true,"brand":%q,"category":%q,"sku":%q}`, brand, cat, skuCode)
				case slot < 19:
					sourceType = "review"
					sourceID = fmt.Sprintf("synth-rev-%05d", globalIdx)
					rating := 3 + int((r1>>48)%3)
					title = fmt.Sprintf("%s %s 用户实测评价 (%d星)", brand, cat, rating)
					content = fmt.Sprintf("在%s场景连续使用两周，优点：%s，%s表现稳定；不足：%s。", scene, pro, spec1, con)
					searchText = rag.BuildSearchText(title, content)
					metaJSON = fmt.Sprintf(`{"synthetic":true,"rating":%d,"sku":%q}`, rating, skuCode)
				default:
					sourceType = "coupon"
					sourceID = fmt.Sprintf("synth-cpn-%05d", globalIdx)
					theme := couponThemes[int(r2%uint64(len(couponThemes)))]
					minAmt := 50 + int((r1>>40)%8)*50
					disc := 10 + int((r3>>40)%6)*5
					title = fmt.Sprintf("%s 活动券 %s", theme, skuCode)
					content = fmt.Sprintf("%s：适用于%s品类，满%d减%d，%s库存通用。", theme, cat, minAmt, disc, region)
					searchText = rag.BuildSearchText(title, content)
					metaJSON = fmt.Sprintf(`{"synthetic":true,"min_order":%d,"discount":%d}`, minAmt, disc)
				}

				// Mix two base embeddings + Gaussian perturbation (sigma=0.25) for diverse HNSW geometry.
				bA := base[int(r1%uint64(len(base)))].Embedding
				bB := base[int(r2%uint64(len(base)))].Embedding
				mixed := mixAndPerturbVectors(bA, bB, seed^globalIdx, 0.25, dims)
				vecLit, err := rag.FormatVectorLiteralWithDim(mixed, dims)
				if err != nil {
					_ = tx.Rollback()
					return err
				}

				id := fmt.Sprintf("kc-scale-%05d", globalIdx)
				if idx > 0 {
					qb.WriteString(", ")
				}
				baseParam := idx*10 + 1
				qb.WriteString(fmt.Sprintf(
					"($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d::vector, $%d::jsonb)",
					baseParam, baseParam+1, baseParam+2, baseParam+3, baseParam+4,
					baseParam+5, baseParam+6, baseParam+7, baseParam+8, baseParam+9,
				))
				args = append(args,
					id, sourceType, sourceID, nil, skuCode,
					title, content, searchText, vecLit, metaJSON,
				)
			}

			if _, err := tx.ExecContext(ctx, qb.String(), args...); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("insert diverse batch %d..%d: %w", start, end, err)
			}
		}

		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func mixAndPerturbVectors(a, b []float32, seed uint64, sigma float64, dims int) []float32 {
	if dims <= 0 || len(a) != dims {
		dims = len(a)
	}
	out := make([]float32, dims)
	var sumSq float64
	for i := 0; i < dims; i++ {
		z := splitMix64(seed*0x9e3779b97f4a7c15 + uint64(i)*0xbf58476d1ce4e5b9 + 0x94d049bb133111eb)
		u1 := float64((z&0xffffffff)+1) / 4294967297.0
		u2 := float64(((z>>32)&0xffffffff)+1) / 4294967297.0
		gauss := math.Sqrt(-2.0*math.Log(u1)) * math.Cos(2.0*math.Pi*u2)
		val := 0.5*(float64(a[i])+float64(b[i])) + sigma*gauss
		out[i] = float32(val)
		sumSq += val * val
	}
	norm := math.Sqrt(sumSq)
	if norm > 0 {
		inv := float32(1.0 / norm)
		for i := range out {
			out[i] *= inv
		}
	}
	return out
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func runPG16ScaleExplainSuite(
	ctx context.Context,
	sqlDB *sql.DB,
	vectorSampleQuery string,
	ftsSampleQuery string,
	efSearch int,
	dims int,
	rowCount int,
	embedder rag.Embedder,
) (string, E6ScaleExplainStats, error) {
	if efSearch <= 0 {
		efSearch = rag.DefaultHNSWEfSearch
	}
	probeVec, err := embedder.Embed(ctx, vectorSampleQuery)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("embed scale explain probe query: %w", err)
	}
	probeLit, err := rag.FormatVectorLiteralWithDim(probeVec, dims)
	if err != nil {
		return "", E6ScaleExplainStats{}, err
	}

	const predicateLabel = "WHERE deleted_at IS NULL AND source_type IN ('product', 'review')"
	const vectorSQL = `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
		FROM knowledge_chunks
		WHERE embedding IS NOT NULL
		  AND deleted_at IS NULL
		  AND source_type IN ('product', 'review')
		ORDER BY embedding <=> $1::vector ASC
		LIMIT $2
	`

	// 1. Forced full-table SeqScan (enable_indexscan=off, enable_bitmapscan=off).
	seqLines, err := queryExplainForcedSeqScan(ctx, sqlDB, efSearch, vectorSQL, probeLit, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("seqscan explain: %w", err)
	}
	seqJoined := strings.Join(seqLines, "\n")
	seqExecMS := parseExplainExecutionMS(seqLines)
	seqHit, seqRead := parseExplainTopBuffers(seqLines)
	seqNode := findScanPlanNode(seqLines, "Seq Scan", "Index Scan")

	// 2. Native default PG16 Vector Top-20 plan (zero planner hack, zero dropped indexes, real source_type filter).
	hnswLines, err := queryExplainInReadOnlyTx(ctx, sqlDB, efSearch, false, vectorSQL, probeLit, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("native hnsw explain: %w", err)
	}
	hnswJoined := strings.Join(hnswLines, "\n")
	hnswHit := strings.Contains(hnswJoined, "idx_knowledge_chunks_embedding_hnsw")
	hnswExecMS := parseExplainExecutionMS(hnswLines)
	hnswBufHit, hnswBufRead := parseExplainTopBuffers(hnswLines)
	hnswNode := findScanPlanNode(hnswLines, "Index Scan", "Seq Scan")

	// 3. Before (4b7a8ed OR + ts_rank_cd) vs After (production selective conjunction + ts_rank) FTS EXPLAIN on exact same query & predicate.
	tokens := rag.TokenizeQuery(ftsSampleQuery)
	if len(tokens) == 0 {
		tokens = []string{"降噪", "续航"}
	}
	orTSQuery := strings.Join(tokens, " | ")
	selTSQuery := rag.BuildSelectiveTSQuery(ftsSampleQuery)
	if selTSQuery == "" {
		selTSQuery = orTSQuery
	}

	ftsBeforeLines, err := queryExplainLines(ctx, sqlDB, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		  AND source_type IN ('product', 'review')
		  AND tsv @@ to_tsquery('simple', $1)
		ORDER BY fts_score DESC, id ASC
		LIMIT $2
	`, orTSQuery, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("before fts explain: %w", err)
	}
	ftsBeforeJoined := strings.Join(ftsBeforeLines, "\n")
	ftsBeforeExecMS := parseExplainExecutionMS(ftsBeforeLines)
	ftsBeforeNode := findScanPlanNode(ftsBeforeLines, "Bitmap Index Scan", "Index Scan", "Seq Scan")
	ftsBeforeGINRows := parseExplainGINCandidateRows(ftsBeforeLines)

	ftsLines, err := queryExplainLines(ctx, sqlDB, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, ts_rank('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		  AND source_type IN ('product', 'review')
		  AND tsv @@ to_tsquery('simple', $1)
		ORDER BY fts_score DESC, id ASC
		LIMIT $2
	`, selTSQuery, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("after native fts explain: %w", err)
	}
	ftsJoined := strings.Join(ftsLines, "\n")
	ginHit := strings.Contains(ftsJoined, "idx_knowledge_chunks_tsv")
	ftsExecMS := parseExplainExecutionMS(ftsLines)
	ftsBufHit, ftsBufRead := parseExplainTopBuffers(ftsLines)
	ftsNode := findScanPlanNode(ftsLines, "Bitmap Index Scan", "Index Scan", "Seq Scan")
	ftsAfterGINRows := parseExplainGINCandidateRows(ftsLines)

	// If the selective query returned 0 rows and differs from OR fallback, also run & account for the production OR fallback EXPLAIN.
	var ftsFallbackJoined string
	if ftsAfterGINRows == 0 && selTSQuery != orTSQuery {
		if fbLines, fbErr := queryExplainLines(ctx, sqlDB, `
			EXPLAIN (ANALYZE, BUFFERS)
			SELECT id, ts_rank('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
			FROM knowledge_chunks
			WHERE deleted_at IS NULL
			  AND source_type IN ('product', 'review')
			  AND tsv @@ to_tsquery('simple', $1)
			ORDER BY fts_score DESC, id ASC
			LIMIT $2
		`, orTSQuery, 20); fbErr == nil {
			ftsFallbackJoined = strings.Join(fbLines, "\n")
			ftsExecMS += parseExplainExecutionMS(fbLines)
			fbHit, fbRead := parseExplainTopBuffers(fbLines)
			ftsBufHit += fbHit
			ftsBufRead += fbRead
			ftsAfterGINRows = parseExplainGINCandidateRows(fbLines)
			ftsNode = findScanPlanNode(fbLines, "Bitmap Index Scan", "Index Scan", "Seq Scan")
		}
	}

	speedup := 0.0
	if hnswExecMS > 0 {
		speedup = round2(seqExecMS / hnswExecMS)
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("# PG16 Scale %d Rows EXPLAIN (ANALYZE, BUFFERS) (%s)\n", rowCount, nowUTCISO()))
	b.WriteString(fmt.Sprintf("# probe_vector_source=live_embedder (512d) hnsw.ef_search=%d predicate=%s\n", efSearch, predicateLabel))
	b.WriteString("# planner_policy=native_default (NO indexes dropped, NO enable_seqscan=off)\n\n")

	b.WriteString(fmt.Sprintf("## 1. 50k Full-Table SeqScan (SET LOCAL enable_indexscan=off; SET LOCAL enable_bitmapscan=off; query=%s)\n", vectorSampleQuery))
	b.WriteString(seqJoined + "\n\n")

	b.WriteString(fmt.Sprintf("## 2. 50k Vector Top-20 Native Default Plan (zero planner hack, query=%s)\n", vectorSampleQuery))
	b.WriteString(hnswJoined + "\n\n")

	b.WriteString(fmt.Sprintf("## 3. 50k FTS Before Fix (4b7a8ed OR + ts_rank_cd, query=%s, tsquery=%s)\n", ftsSampleQuery, orTSQuery))
	b.WriteString(ftsBeforeJoined + "\n\n")

	b.WriteString(fmt.Sprintf("## 4. 50k FTS After Fix (Production Selective + ts_rank, query=%s, tsquery=%s)\n", ftsSampleQuery, selTSQuery))
	b.WriteString(ftsJoined + "\n")
	if ftsFallbackJoined != "" {
		b.WriteString(fmt.Sprintf("\n## 4b. 50k FTS Production OR Fallback (triggered on 0 selective hits, tsquery=%s)\n", orTSQuery))
		b.WriteString(ftsFallbackJoined + "\n")
	}

	stats := E6ScaleExplainStats{
		PredicateFilter:         predicateLabel,
		VectorSampleQuery:       vectorSampleQuery,
		FTSSampleQuery:          ftsSampleQuery,
		SeqScanExecutionMS:      round2(seqExecMS),
		SeqScanSharedHit:        seqHit,
		SeqScanSharedRead:       seqRead,
		SeqScanPlanNode:         seqNode,
		HNSWExecutionMS:         round2(hnswExecMS),
		HNSWSharedHit:           hnswBufHit,
		HNSWSharedRead:          hnswBufRead,
		HNSWNativeIndexSelected: hnswHit,
		HNSWPlanNode:            hnswNode,
		SeqScanOverHNSWSpeedup:  speedup,
		FTSBeforeExecutionMS:    round2(ftsBeforeExecMS),
		FTSBeforePlanNode:       ftsBeforeNode,
		FTSBeforeGINRows:        ftsBeforeGINRows,
		FTSExecutionMS:          round2(ftsExecMS),
		FTSSharedHit:            ftsBufHit,
		FTSSharedRead:           ftsBufRead,
		GINNativeIndexSelected:  ginHit,
		FTSPlanNode:             ftsNode,
		FTSAfterGINRows:         ftsAfterGINRows,
	}
	return b.String(), stats, nil
}

func queryExplainForcedSeqScan(ctx context.Context, sqlDB *sql.DB, efSearch int, query string, args ...any) ([]string, error) {
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var applied string
	if err := tx.QueryRowContext(ctx, "SELECT set_config('hnsw.ef_search', $1::text, true)", fmt.Sprintf("%d", efSearch)).Scan(&applied); err != nil {
		return nil, err
	}
	for _, stmt := range []string{
		"SET LOCAL enable_indexscan = off",
		"SET LOCAL enable_bitmapscan = off",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return nil, err
		}
	}
	lines, err := queryExplainTxLines(ctx, tx, query, args...)
	if err != nil {
		return nil, err
	}
	_ = tx.Commit()
	return lines, nil
}

var (
	execTimeRe   = regexp.MustCompile(`Execution Time:\s*([0-9.]+)\s*ms`)
	sharedHitRe  = regexp.MustCompile(`shared hit=(\d+)`)
	sharedReadRe = regexp.MustCompile(`read=(\d+)`)
	actualRowsRe = regexp.MustCompile(`actual time=[0-9.]+\.\.[0-9.]+\s+rows=(\d+)`)
)

func parseExplainExecutionMS(lines []string) float64 {
	for _, line := range lines {
		if m := execTimeRe.FindStringSubmatch(line); len(m) == 2 {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				return v
			}
		}
	}
	return 0
}

func parseExplainGINCandidateRows(lines []string) int64 {
	for _, line := range lines {
		if strings.Contains(line, "Bitmap Index Scan on idx_knowledge_chunks_tsv") ||
			strings.Contains(line, "Index Scan using idx_knowledge_chunks_tsv") {
			if m := actualRowsRe.FindStringSubmatch(line); len(m) == 2 {
				if v, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					return v
				}
			}
		}
	}
	for _, line := range lines {
		if strings.Contains(line, "Bitmap Heap Scan") || strings.Contains(line, "Seq Scan") {
			if m := actualRowsRe.FindStringSubmatch(line); len(m) == 2 {
				if v, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					return v
				}
			}
		}
	}
	return 0
}

func parseExplainTopBuffers(lines []string) (hit int64, read int64) {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Buffers:") {
			if m := sharedHitRe.FindStringSubmatch(trimmed); len(m) == 2 {
				hit, _ = strconv.ParseInt(m[1], 10, 64)
			}
			if m := sharedReadRe.FindStringSubmatch(trimmed); len(m) == 2 {
				read, _ = strconv.ParseInt(m[1], 10, 64)
			}
			return hit, read
		}
	}
	return 0, 0
}

func findScanPlanNode(lines []string, keywords ...string) string {
	// Prefer scan nodes operating directly on knowledge_chunks (avoiding auxiliary InitPlan/subquery scans on coupons).
	for _, kw := range keywords {
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.Contains(trimmed, kw) && strings.Contains(trimmed, "knowledge_chunks") {
				return trimmed
			}
		}
	}
	for _, kw := range keywords {
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.Contains(trimmed, kw) {
				return trimmed
			}
		}
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "->") {
			return trimmed
		}
	}
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return ""
}
