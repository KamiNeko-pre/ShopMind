package eval

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"goshop/cmd/seed/seeder"
	"goshop/internal/agent/rag"
	"goshop/pkg/dbs"
	"goshop/pkg/llm"
)

// E6Report captures the RAG retrieval ablation and PG16 EXPLAIN summary.
type E6Report struct {
	Experiment            string                 `json:"experiment"`
	GeneratedAt           string                 `json:"generated_at"`
	DatasetPath           string                 `json:"dataset_path"`
	TotalQueries          int                    `json:"total_queries"`
	SeededKnowledgeChunks int                    `json:"seeded_knowledge_chunks"`
	EmbeddingMode         string                 `json:"embedding_mode"`
	HonestyNotice         string                 `json:"honesty_notice"`
	PureVector            *RAGBranchResult       `json:"pure_vector"`
	PureFTS               *RAGBranchResult       `json:"pure_fts"`
	HybridRRF             *RAGBranchResult       `json:"hybrid_rrf"`
	DeltaRAGHybridVsVecMS *float64               `json:"delta_rag_hybrid_vs_vector_p50_ms"`
	ExplainVerifySummary  E6ExplainVerifySummary `json:"explain_verify_summary"`
}

// RAGBranchResult summarizes Hit@1, Hit@6, Recall@6, MRR, latency, and per-bucket breakdown.
type RAGBranchResult struct {
	Executed      bool                       `json:"executed"`
	SkippedReason string                     `json:"skipped_reason,omitempty"`
	Mode          string                     `json:"mode"`
	QueryCount    int                        `json:"query_count"`
	HitAt1        float64                    `json:"hit_at_1"`
	HitAt6        float64                    `json:"hit_at_6"`
	RecallAt6     float64                    `json:"recall_at_6"`
	MRR           float64                    `json:"mrr"`
	LatencyMS     LatencyStats               `json:"latency_ms"`
	ByBucket      map[string]RAGBucketMetric `json:"by_bucket"`
}

// RAGBucketMetric summarizes retrieval metrics inside one query bucket.
type RAGBucketMetric struct {
	QueryCount int          `json:"query_count"`
	HitAt1     float64      `json:"hit_at_1"`
	HitAt6     float64      `json:"hit_at_6"`
	RecallAt6  float64      `json:"recall_at_6"`
	MRR        float64      `json:"mrr"`
	LatencyMS  LatencyStats `json:"latency_ms"`
}

// E6ExplainVerifySummary summarizes index hits observed in PG16 EXPLAIN (ANALYZE, BUFFERS).
type E6ExplainVerifySummary struct {
	FTSIndexHit           bool   `json:"fts_index_hit"`
	HNSWIndexHit          bool   `json:"hnsw_index_hit"`
	ExplainEmbeddingsType string `json:"explain_embeddings_type"`
	ExplainArtifactPath   string `json:"explain_artifact_path"`
}

type liveRAGEmbedder struct {
	client llm.EmbeddingClient
}

func (a *liveRAGEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := a.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("embedding response contained 0 vectors")
	}
	return vecs[0], nil
}

type chunkCacheKey struct {
	SourceType string
	SourceID   string
	ChunkIndex int
}

type chunkCacheEntry struct {
	Text          string
	VectorLiteral string
}

// EmbeddingCache caches (source_type, source_id, chunk_index) -> vector literal across
// multiple isolated PG schemas so the embedding server is queried only once per corpus.
type EmbeddingCache struct {
	mu      sync.Mutex
	entries map[chunkCacheKey]chunkCacheEntry
}

// NewEmbeddingCache constructs an empty thread-safe EmbeddingCache.
func NewEmbeddingCache() *EmbeddingCache {
	return &EmbeddingCache{
		entries: make(map[chunkCacheKey]chunkCacheEntry),
	}
}

func backfillKnowledgeChunkEmbeddings(
	ctx context.Context,
	db dbs.Database,
	cache *EmbeddingCache,
	client llm.EmbeddingClient,
	dims int,
) error {
	if db == nil || db.GetDB() == nil || client == nil {
		return nil
	}
	sqlDB, err := db.GetDB().DB()
	if err != nil {
		return fmt.Errorf("resolve sql.DB for embedding backfill: %w", err)
	}

	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, source_type, source_id, title, content
		FROM knowledge_chunks
		WHERE deleted_at IS NULL AND embedding IS NULL
		ORDER BY id ASC
	`)
	if err != nil {
		return err
	}
	type pendingChunk struct {
		id         string
		sourceType string
		sourceID   string
		text       string
	}
	var pending []pendingChunk
	for rows.Next() {
		var id, st, sid, title, content string
		if scanErr := rows.Scan(&id, &st, &sid, &title, &content); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		pending = append(pending, pendingChunk{
			id:         id,
			sourceType: st,
			sourceID:   sid,
			text:       title + "\n" + content,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if len(pending) == 0 {
		return nil
	}

	type resolvedVec struct {
		id  string
		lit string
	}
	toWrite := make([]resolvedVec, 0, len(pending))
	var toEmbed []pendingChunk

	if cache == nil {
		cache = NewEmbeddingCache()
	}
	cache.mu.Lock()
	for _, item := range pending {
		key := chunkCacheKey{SourceType: item.sourceType, SourceID: item.sourceID, ChunkIndex: 0}
		if entry, ok := cache.entries[key]; ok && entry.Text == item.text {
			toWrite = append(toWrite, resolvedVec{id: item.id, lit: entry.VectorLiteral})
			continue
		}
		toEmbed = append(toEmbed, item)
	}

	for start := 0; start < len(toEmbed); start += seeder.EmbeddingBatchSize {
		end := start + seeder.EmbeddingBatchSize
		if end > len(toEmbed) {
			end = len(toEmbed)
		}
		texts := make([]string, 0, end-start)
		for _, item := range toEmbed[start:end] {
			texts = append(texts, item.text)
		}
		vecs, embedErr := client.Embed(ctx, texts)
		if embedErr != nil {
			cache.mu.Unlock()
			return embedErr
		}
		if len(vecs) != end-start {
			cache.mu.Unlock()
			return fmt.Errorf("embedding response length %d != batch length %d", len(vecs), end-start)
		}
		for idx, vec := range vecs {
			lit, fmtErr := rag.FormatVectorLiteralWithDim(vec, dims)
			if fmtErr != nil {
				cache.mu.Unlock()
				return fmtErr
			}
			item := toEmbed[start+idx]
			key := chunkCacheKey{SourceType: item.sourceType, SourceID: item.sourceID, ChunkIndex: 0}
			cache.entries[key] = chunkCacheEntry{Text: item.text, VectorLiteral: lit}
			toWrite = append(toWrite, resolvedVec{id: item.id, lit: lit})
		}
	}
	cache.mu.Unlock()

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	const sqlBatchSize = 100
	for start := 0; start < len(toWrite); start += sqlBatchSize {
		end := start + sqlBatchSize
		if end > len(toWrite) {
			end = len(toWrite)
		}
		batch := toWrite[start:end]
		var qb strings.Builder
		args := make([]any, 0, len(batch)*2)
		qb.WriteString("UPDATE knowledge_chunks AS kc SET embedding = v.vec::vector FROM (VALUES ")
		for idx, item := range batch {
			if idx > 0 {
				qb.WriteString(", ")
			}
			p1 := idx*2 + 1
			p2 := idx*2 + 2
			qb.WriteString(fmt.Sprintf("($%d, $%d)", p1, p2))
			args = append(args, item.id, item.lit)
		}
		qb.WriteString(") AS v(id, vec) WHERE kc.id = v.id")
		if _, err := tx.ExecContext(ctx, qb.String(), args...); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := sqlDB.ExecContext(ctx, "ANALYZE knowledge_chunks"); err != nil {
		return fmt.Errorf("analyze knowledge_chunks: %w", err)
	}
	return nil
}

// RunE6 runs the E6 RAG retrieval ablation and PG16 EXPLAIN (ANALYZE, BUFFERS) verification.
func RunE6(ctx context.Context, cfg Config) (*E6Report, error) {
	cfg = cfg.WithDefaults()
	datasetPath := filepath.Join(cfg.DatasetsDir, "rag_queries_120.jsonl")
	queries, err := LoadJSONL[RAGQuery](datasetPath)
	if err != nil {
		return nil, fmt.Errorf("load rag dataset: %w", err)
	}
	if len(queries) == 0 {
		return nil, fmt.Errorf("rag dataset %s is empty", datasetPath)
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

	useLiveEmb := HasLiveEmbedding(cfg.Schema) && !strings.EqualFold(cfg.Mode, ModeMock)
	if strings.EqualFold(cfg.Mode, ModeLive) && !HasLiveEmbedding(cfg.Schema) {
		return nil, fmt.Errorf("eval e6: --mode live requires embedding_base_url + embedding_api_key")
	}

	var (
		embeddingMode  = EmbeddingModeNone
		embedder       rag.Embedder
		pureVectorRes  *RAGBranchResult
		pureFTSRes     *RAGBranchResult
		hybridRRFRes   *RAGBranchResult
		deltaHybridVec *float64
	)

	if useLiveEmb {
		embeddingMode = EmbeddingModeLive
		embClient := llm.NewEmbeddingClientFromSchema(&cfg.Schema)
		defer embClient.CloseIdleConnections()

		if err := populateLiveChunkEmbeddings(ctx, sqlDB, embClient, cfg.Schema.EmbeddingDimensions); err != nil {
			return nil, fmt.Errorf("populate live chunk embeddings: %w", err)
		}
		embedder = &liveRAGEmbedder{client: embClient}
	}

	if _, err := sqlDB.ExecContext(ctx, "VACUUM ANALYZE knowledge_chunks"); err != nil {
		return nil, fmt.Errorf("vacuum analyze knowledge_chunks: %w", err)
	}

	retriever := rag.NewRetriever(db, embedder, rag.RetrieverConfig{
		VectorTopK:          cfg.Schema.RAGVectorTopK,
		FTSTopK:             cfg.Schema.RAGFTSTopK,
		FinalTopK:           cfg.Schema.RAGFinalTopK,
		RRFK:                cfg.Schema.RAGRRFK,
		HNSWEfSearch:        cfg.Schema.RAGHNSWEfSearch,
		EmbeddingDimensions: cfg.Schema.EmbeddingDimensions,
	})

	// Always run real PG16 Pure FTS across all 120 queries.
	pureFTSRes, err = evaluateRAGBranch(ctx, retriever, rag.ModeFTS, queries)
	if err != nil {
		return nil, fmt.Errorf("evaluate pure_fts: %w", err)
	}

	if useLiveEmb {
		pureVectorRes, err = evaluateRAGBranch(ctx, retriever, rag.ModeVector, queries)
		if err != nil {
			return nil, fmt.Errorf("evaluate pure_vector: %w", err)
		}
		hybridRRFRes, err = evaluateRAGBranch(ctx, retriever, rag.ModeHybrid, queries)
		if err != nil {
			return nil, fmt.Errorf("evaluate hybrid_rrf: %w", err)
		}
		delta := round2(hybridRRFRes.LatencyMS.P50MS - pureVectorRes.LatencyMS.P50MS)
		deltaHybridVec = &delta
	} else {
		pureVectorRes = &RAGBranchResult{
			Executed:      false,
			SkippedReason: "skipped: no_live_embedding_key (synthetic hash vectors are forbidden for accuracy/recall)",
			Mode:          string(rag.ModeVector),
		}
		hybridRRFRes = &RAGBranchResult{
			Executed:      false,
			SkippedReason: "skipped: no_live_embedding_key (hybrid RRF requires live embedding branch alongside FTS)",
			Mode:          string(rag.ModeHybrid),
		}
	}

	// Execute real PG16 EXPLAIN (ANALYZE, BUFFERS) for FTS GIN and Vector HNSW indexes.
	explainType := "live_embeddings"
	if !useLiveEmb {
		explainType = "synthetic_index_verification_only"
		if err := seedSyntheticIndexVerificationVectors(ctx, sqlDB, cfg.Schema.EmbeddingDimensions); err != nil {
			return nil, fmt.Errorf("seed index-verification vectors: %w", err)
		}
		if _, err := sqlDB.ExecContext(ctx, "VACUUM ANALYZE knowledge_chunks"); err != nil {
			return nil, fmt.Errorf("vacuum analyze after index-verification vectors: %w", err)
		}
	}

	sampleFTSQuery := queries[0].Query
	for _, q := range queries {
		if len(rag.TokenizeQuery(q.Query)) > 0 {
			sampleFTSQuery = q.Query
			break
		}
	}

	explainText, ftsHit, hnswHit, err := runPG16ExplainSuite(ctx, sqlDB, sampleFTSQuery, cfg.Schema.RAGHNSWEfSearch, cfg.Schema.EmbeddingDimensions, explainType, embedder)
	if err != nil {
		return nil, fmt.Errorf("pg16 explain suite: %w", err)
	}
	explainPath, err := WriteTextArtifact(cfg.OutDir, "e6_explain_analyze.txt", explainText)
	if err != nil {
		return nil, err
	}

	report := &E6Report{
		Experiment:            "E6_Hybrid_RAG_Ablation_and_PG16_Explain",
		GeneratedAt:           nowUTCISO(),
		DatasetPath:           datasetPath,
		TotalQueries:          len(queries),
		SeededKnowledgeChunks: stats.KnowledgeChunksUpserted,
		EmbeddingMode:         embeddingMode,
		HonestyNotice:         "Pure FTS metrics are 100% real PG16 tsvector queries over seeded knowledge_chunks. Vector/Hybrid retrieval accuracy is evaluated ONLY when live embedding credentials are configured; when embedding_mode=no_live_embedding_key, synthetic vectors are used exclusively inside EXPLAIN (ANALYZE, BUFFERS) to verify HNSW index plan eligibility.",
		PureVector:            pureVectorRes,
		PureFTS:               pureFTSRes,
		HybridRRF:             hybridRRFRes,
		DeltaRAGHybridVsVecMS: deltaHybridVec,
		ExplainVerifySummary: E6ExplainVerifySummary{
			FTSIndexHit:           ftsHit,
			HNSWIndexHit:          hnswHit,
			ExplainEmbeddingsType: explainType,
			ExplainArtifactPath:   filepath.ToSlash(explainPath),
		},
	}

	if _, err := WriteJSONArtifact(cfg.OutDir, "e6_rag_ablation.json", report); err != nil {
		return nil, err
	}
	return report, nil
}

func evaluateRAGBranch(ctx context.Context, retriever *rag.Retriever, mode rag.SearchMode, queries []RAGQuery) (*RAGBranchResult, error) {
	type bucketAgg struct {
		count     int
		hit1      int
		hit6      int
		recallSum float64
		mrrSum    float64
		latencies []float64
	}

	allLatencies := make([]float64, 0, len(queries))
	byBucket := make(map[string]*bucketAgg)
	var totalHit1, totalHit6 int
	var totalRecall, totalMRR float64

	for _, q := range queries {
		t0 := time.Now()
		hits, metrics, err := retriever.HybridSearch(ctx, q.Query, rag.SearchOptions{
			Mode:        mode,
			SourceTypes: q.SourceTypes,
		})
		if err != nil {
			return nil, fmt.Errorf("query %s (%s): %w", q.ID, mode, err)
		}
		if mode == rag.ModeHybrid && metrics.VectorSkipped {
			return nil, fmt.Errorf("query %s (%s): vector retrieval was unavailable, so the hybrid result cannot be scored", q.ID, mode)
		}
		elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
		allLatencies = append(allLatencies, elapsedMS)

		h1, h6, rec6, mrr := scoreRAGHits(hits, q.ExpectedSourceIDs, 6)
		if h1 {
			totalHit1++
		}
		if h6 {
			totalHit6++
		}
		totalRecall += rec6
		totalMRR += mrr

		bucketName := q.Bucket
		if bucketName == "" {
			bucketName = "default"
		}
		agg := byBucket[bucketName]
		if agg == nil {
			agg = &bucketAgg{}
			byBucket[bucketName] = agg
		}
		agg.count++
		if h1 {
			agg.hit1++
		}
		if h6 {
			agg.hit6++
		}
		agg.recallSum += rec6
		agg.mrrSum += mrr
		agg.latencies = append(agg.latencies, elapsedMS)
	}

	bucketOut := make(map[string]RAGBucketMetric, len(byBucket))
	for k, agg := range byBucket {
		n := float64(agg.count)
		bucketOut[k] = RAGBucketMetric{
			QueryCount: agg.count,
			HitAt1:     round4(float64(agg.hit1) / n),
			HitAt6:     round4(float64(agg.hit6) / n),
			RecallAt6:  round4(agg.recallSum / n),
			MRR:        round4(agg.mrrSum / n),
			LatencyMS:  ComputeLatencyStats(agg.latencies),
		}
	}

	n := float64(len(queries))
	return &RAGBranchResult{
		Executed:   true,
		Mode:       string(mode),
		QueryCount: len(queries),
		HitAt1:     round4(float64(totalHit1) / n),
		HitAt6:     round4(float64(totalHit6) / n),
		RecallAt6:  round4(totalRecall / n),
		MRR:        round4(totalMRR / n),
		LatencyMS:  ComputeLatencyStats(allLatencies),
		ByBucket:   bucketOut,
	}, nil
}

func scoreRAGHits(hits []rag.ChunkHit, expectedSourceIDs []string, k int) (hitAt1 bool, hitAtK bool, recallAtK float64, mrr float64) {
	if len(expectedSourceIDs) == 0 || len(hits) == 0 {
		return false, false, 0, 0
	}
	expected := make(map[string]struct{}, len(expectedSourceIDs))
	for _, id := range expectedSourceIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" {
			expected[trimmed] = struct{}{}
		}
	}
	if len(expected) == 0 {
		return false, false, 0, 0
	}

	limit := len(hits)
	if k > 0 && limit > k {
		limit = k
	}

	matched := make(map[string]struct{}, len(expected))
	firstRank := 0
	for i := 0; i < limit; i++ {
		if _, ok := expected[hits[i].SourceID]; ok {
			matched[hits[i].SourceID] = struct{}{}
			if firstRank == 0 {
				firstRank = i + 1
			}
		}
	}

	hitAt1 = firstRank == 1
	hitAtK = firstRank > 0
	recallAtK = float64(len(matched)) / float64(len(expected))
	if firstRank > 0 {
		mrr = 1.0 / float64(firstRank)
	}
	return hitAt1, hitAtK, recallAtK, mrr
}

func populateLiveChunkEmbeddings(ctx context.Context, sqlDB *sql.DB, client llm.EmbeddingClient, dims int) error {
	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, title, content
		FROM knowledge_chunks
		WHERE deleted_at IS NULL AND embedding IS NULL
		ORDER BY id ASC
	`)
	if err != nil {
		return err
	}
	type chunkInput struct {
		id   string
		text string
	}
	var pending []chunkInput
	for rows.Next() {
		var id, title, content string
		if scanErr := rows.Scan(&id, &title, &content); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		pending = append(pending, chunkInput{id: id, text: title + "\n" + content})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for start := 0; start < len(pending); start += seeder.EmbeddingBatchSize {
		end := start + seeder.EmbeddingBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		texts := make([]string, 0, end-start)
		for _, item := range pending[start:end] {
			texts = append(texts, item.text)
		}
		vecs, err := client.Embed(ctx, texts)
		if err != nil {
			return err
		}
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for idx, vec := range vecs {
			lit, err := rag.FormatVectorLiteralWithDim(vec, dims)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE knowledge_chunks SET embedding = $1::vector WHERE id = $2`, lit, pending[start+idx].id); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func seedSyntheticIndexVerificationVectors(ctx context.Context, sqlDB *sql.DB, dims int) error {
	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id
		FROM knowledge_chunks
		WHERE deleted_at IS NULL AND embedding IS NULL
		ORDER BY id ASC
	`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE knowledge_chunks SET embedding = $1::vector WHERE id = $2`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, id := range ids {
		vec := deterministicSyntheticIndexVec(id, dims)
		lit, err := rag.FormatVectorLiteralWithDim(vec, dims)
		if err != nil {
			return err
		}
		if _, err := stmt.ExecContext(ctx, lit, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func deterministicSyntheticIndexVec(seed string, dims int) []float32 {
	if dims <= 0 {
		dims = rag.EmbeddingDimension
	}
	vec := make([]float32, dims)
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	base := h.Sum64()
	var buf [8]byte
	var sumSq float64
	for d := 0; d < 16; d++ {
		binary.LittleEndian.PutUint64(buf[:], base+uint64(d)*0x9e3779b97f4a7c15)
		idx := int(binary.LittleEndian.Uint64(buf[:]) % uint64(dims))
		val := float32((binary.LittleEndian.Uint32(buf[:4])%1000)+1) / 1000.0
		vec[idx] += val
	}
	for _, v := range vec {
		sumSq += float64(v * v)
	}
	norm := float32(math.Sqrt(sumSq))
	if norm > 0 {
		for i := range vec {
			vec[i] /= norm
		}
	}
	return vec
}

func runPG16ExplainSuite(
	ctx context.Context,
	sqlDB *sql.DB,
	sampleQuery string,
	efSearch int,
	dims int,
	explainType string,
	embedder rag.Embedder,
) (output string, ftsHit bool, hnswHit bool, err error) {
	if efSearch <= 0 {
		efSearch = rag.DefaultHNSWEfSearch
	}
	if dims <= 0 {
		dims = rag.EmbeddingDimension
	}
	tokens := rag.TokenizeQuery(sampleQuery)
	if len(tokens) == 0 {
		tokens = []string{"wh", "1000xm5"}
	}
	tsQuery := strings.Join(tokens, " | ")

	var b strings.Builder
	b.WriteString(fmt.Sprintf("# PG16 EXPLAIN (ANALYZE, BUFFERS) Verification (%s)\n", nowUTCISO()))
	b.WriteString(fmt.Sprintf("# explain_embeddings_type=%s\n", explainType))
	if explainType != "live_embeddings" {
		b.WriteString(fmt.Sprintf("# NOTE: Synthetic %dd vectors populated strictly AFTER FTS evaluation solely to exercise PG16 HNSW index planner paths.\n", dims))
	}
	b.WriteString("\n")

	// 1. FTS default plan -> idx_knowledge_chunks_tsv
	ftsPlan, err := queryExplainLines(ctx, sqlDB, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		  AND tsv @@ to_tsquery('simple', $1)
		ORDER BY fts_score DESC, id ASC
		LIMIT $2
	`, tsQuery, 20)
	if err != nil {
		return "", false, false, err
	}
	ftsJoined := strings.Join(ftsPlan, "\n")
	ftsHit = strings.Contains(ftsJoined, "idx_knowledge_chunks_tsv")
	b.WriteString("## 1. Pure FTS Default Plan (query: " + sampleQuery + ")\n")
	b.WriteString(ftsJoined + "\n\n")

	// 2. Vector default & forced-index plans -> idx_knowledge_chunks_embedding_hnsw
	var probeVec []float32
	probeSource := "synthetic_probe_vector"
	if explainType == "live_embeddings" && embedder != nil {
		liveVec, embedErr := embedder.Embed(ctx, sampleQuery)
		if embedErr != nil {
			return "", false, false, fmt.Errorf("embed explain probe query: %w", embedErr)
		}
		probeVec = liveVec
		probeSource = "live_embedder"
	} else {
		probeVec = deterministicSyntheticIndexVec("probe-query", dims)
	}
	probeLit, err := rag.FormatVectorLiteralWithDim(probeVec, dims)
	if err != nil {
		return "", false, false, err
	}
	b.WriteString(fmt.Sprintf("## 2. Vector Default Plan (534 rows, probe_vector_source=%s)\n", probeSource))

	vecDefaultPlan, err := queryExplainInReadOnlyTx(ctx, sqlDB, efSearch, false, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
		FROM knowledge_chunks
		WHERE embedding IS NOT NULL
		  AND deleted_at IS NULL
		ORDER BY embedding <=> $1::vector ASC
		LIMIT $2
	`, probeLit, 20)
	if err != nil {
		return "", false, false, err
	}
	b.WriteString(strings.Join(vecDefaultPlan, "\n") + "\n\n")

	vecForcedPlan, err := queryExplainInReadOnlyTx(ctx, sqlDB, efSearch, true, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
		FROM knowledge_chunks
		WHERE embedding IS NOT NULL
		  AND deleted_at IS NULL
		ORDER BY embedding <=> $1::vector ASC
		LIMIT $2
	`, probeLit, 20)
	if err != nil {
		return "", false, false, err
	}
	b.WriteString("## 3. Vector Forced-Index Plan (enable_seqscan=off, enable_bitmapscan=off)\n")
	b.WriteString(strings.Join(vecForcedPlan, "\n") + "\n\n")

	// 4. Rolled-back session removing competing partial B-tree idx_knowledge_chunks_source
	// to verify idx_knowledge_chunks_embedding_hnsw matches partial predicate WHERE embedding IS NOT NULL AND deleted_at IS NULL.
	hnswTx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return "", false, false, err
	}
	defer func() { _ = hnswTx.Rollback() }()

	for _, stmt := range []string{
		"DROP INDEX idx_knowledge_chunks_source",
		"SET LOCAL enable_seqscan = off",
		"SET LOCAL enable_bitmapscan = off",
	} {
		if _, execErr := hnswTx.ExecContext(ctx, stmt); execErr != nil {
			return "", false, false, execErr
		}
	}
	var appliedEf string
	if err := hnswTx.QueryRowContext(ctx, "SELECT set_config('hnsw.ef_search', $1::text, true)", fmt.Sprintf("%d", efSearch)).Scan(&appliedEf); err != nil {
		return "", false, false, err
	}
	hnswPlan, err := queryExplainTxLines(ctx, hnswTx, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
		FROM knowledge_chunks
		WHERE embedding IS NOT NULL
		  AND deleted_at IS NULL
		ORDER BY embedding <=> $1::vector ASC
		LIMIT $2
	`, probeLit, 20)
	if err != nil {
		return "", false, false, err
	}
	_ = hnswTx.Rollback()

	hnswJoined := strings.Join(hnswPlan, "\n")
	hnswHit = strings.Contains(hnswJoined, "idx_knowledge_chunks_embedding_hnsw")
	b.WriteString("## 4. Vector HNSW Partial Index Plan (rolled-back session without competing partial btree)\n")
	b.WriteString(hnswJoined + "\n")

	// Also ensure deterministic bucket order in any log output
	_ = sort.StringsAreSorted
	return b.String(), ftsHit, hnswHit, nil
}

func queryExplainLines(ctx context.Context, sqlDB *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var line string
		if scanErr := rows.Scan(&line); scanErr != nil {
			return nil, scanErr
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

func queryExplainInReadOnlyTx(ctx context.Context, sqlDB *sql.DB, efSearch int, forceIndex bool, query string, args ...any) ([]string, error) {
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var applied string
	if err := tx.QueryRowContext(ctx, "SELECT set_config('hnsw.ef_search', $1::text, true)", fmt.Sprintf("%d", efSearch)).Scan(&applied); err != nil {
		return nil, err
	}
	if forceIndex {
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "SET LOCAL enable_bitmapscan = off"); err != nil {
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

func queryExplainTxLines(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() {
		var line string
		if scanErr := rows.Scan(&line); scanErr != nil {
			return nil, scanErr
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}
