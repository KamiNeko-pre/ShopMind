package eval

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"goshop/internal/agent/rag"
	"goshop/pkg/llm"
)

const DefaultScaleRows = 50000

// E6ScaleReport captures the 50,000-row PG16 native HNSW + GIN scale benchmark.
type E6ScaleReport struct {
	Experiment            string               `json:"experiment"`
	GeneratedAt           string               `json:"generated_at"`
	DatasetPath           string               `json:"dataset_path"`
	TargetRows            int                  `json:"target_rows"`
	BaseSeededChunks      int                  `json:"base_seeded_chunks"`
	FinalKnowledgeChunks  int                  `json:"final_knowledge_chunks"`
	DistinctEmbeddings    int                  `json:"distinct_embeddings"`
	DistinctTSVectors     int                  `json:"distinct_tsvectors"`
	EmbeddingModel        string               `json:"embedding_model"`
	EmbeddingDimensions   int                  `json:"embedding_dimensions"`
	HNSWEfSearch          int                  `json:"hnsw_ef_search"`
	BulkInsertTimeMS      float64              `json:"bulk_insert_time_ms"`
	HNSWBuildTimeMS       float64              `json:"hnsw_build_time_ms"`
	AnalyzeTimeMS         float64              `json:"analyze_time_ms"`
	ExplainComparison     E6ScaleExplainStats  `json:"explain_comparison"`
	QueryCount            int                  `json:"query_count"`
	BucketCounts          map[string]int       `json:"bucket_counts"`
	DBOnlyLatency         E6ScaleBranchSummary `json:"db_only_latency"`
	EndToEndWithEmbedding E6ScaleBranchSummary `json:"end_to_end_with_embedding"`
	ExplainArtifactPath   string               `json:"explain_artifact_path"`
}

// E6ScaleExplainStats records verbatim PG16 EXPLAIN (ANALYZE, BUFFERS) timings and buffers.
type E6ScaleExplainStats struct {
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
	FTSExecutionMS          float64 `json:"fts_execution_ms"`
	FTSSharedHit            int64   `json:"fts_shared_hit"`
	FTSSharedRead           int64   `json:"fts_shared_read"`
	GINNativeIndexSelected  bool    `json:"gin_native_index_selected"`
	FTSPlanNode             string  `json:"fts_plan_node"`
}

// E6ScaleBranchSummary holds Pure Vector, Pure FTS, and Hybrid RRF results at 50k scale.
type E6ScaleBranchSummary struct {
	PureVector *RAGBranchResult `json:"pure_vector"`
	PureFTS    *RAGBranchResult `json:"pure_fts"`
	HybridRRF  *RAGBranchResult `json:"hybrid_rrf"`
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

// RunE6Scale executes the 50,000-row PG16 native HNSW + GIN scale benchmark.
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
		if err := bulkInsertScaledChunks(ctx, sqlDB, baseChunks, scaleRows-len(baseChunks), dims); err != nil {
			return nil, fmt.Errorf("bulk insert scaled chunks: %w", err)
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
	if _, err := sqlDB.ExecContext(ctx, "ANALYZE knowledge_chunks"); err != nil {
		return nil, fmt.Errorf("analyze knowledge_chunks: %w", err)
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

	// Pick sample queries for PG16 EXPLAIN (ANALYZE, BUFFERS).
	vectorSampleQuery := queries[0].Query
	ftsSampleQuery := queries[0].Query
	for _, q := range queries {
		if len(rag.TokenizeQuery(q.Query)) > 0 {
			ftsSampleQuery = q.Query
			break
		}
	}

	explainText, explainStats, err := runPG16ScaleExplainSuite(
		ctx,
		sqlDB,
		vectorSampleQuery,
		ftsSampleQuery,
		cfg.Schema.RAGHNSWEfSearch,
		dims,
		finalCount,
		liveEmb,
	)
	if err != nil {
		return nil, fmt.Errorf("run pg16 scale explain suite: %w", err)
	}

	explainPath, err := WriteTextArtifact(cfg.OutDir, "e6_scale_50k_explain.txt", explainText)
	if err != nil {
		return nil, err
	}

	retrieverCfg := rag.RetrieverConfig{
		VectorTopK:          cfg.Schema.RAGVectorTopK,
		FTSTopK:             cfg.Schema.RAGFTSTopK,
		FinalTopK:           cfg.Schema.RAGFinalTopK,
		RRFK:                cfg.Schema.RAGRRFK,
		HNSWEfSearch:        cfg.Schema.RAGHNSWEfSearch,
		EmbeddingDimensions: dims,
	}

	// Warm up PG16 shared buffers + embedding connection with 1 query before measuring 60 queries.
	liveRetriever := rag.NewRetriever(db, liveEmb, retrieverCfg)
	if _, _, err := liveRetriever.HybridSearch(ctx, queries[0].Query, rag.SearchOptions{
		Mode:        rag.ModeHybrid,
		SourceTypes: queries[0].SourceTypes,
	}); err != nil {
		return nil, fmt.Errorf("warmup hybrid search: %w", err)
	}

	// 1) End-to-end (live local CPU embedding + PG16 DB) across 60 stratified queries.
	e2eVec, err := evaluateRAGBranch(ctx, liveRetriever, rag.ModeVector, queries)
	if err != nil {
		return nil, fmt.Errorf("e2e pure_vector: %w", err)
	}
	e2eFTS, err := evaluateRAGBranch(ctx, liveRetriever, rag.ModeFTS, queries)
	if err != nil {
		return nil, fmt.Errorf("e2e pure_fts: %w", err)
	}
	e2eHybrid, err := evaluateRAGBranch(ctx, liveRetriever, rag.ModeHybrid, queries)
	if err != nil {
		return nil, fmt.Errorf("e2e hybrid_rrf: %w", err)
	}

	// 2) Pure PG DB-only (using the exact same real 512d query vectors recorded during live pass).
	cachedRetriever := rag.NewRetriever(db, &cachedVectorEmbedder{vecs: liveEmb.cache}, retrieverCfg)
	dbVec, err := evaluateRAGBranch(ctx, cachedRetriever, rag.ModeVector, queries)
	if err != nil {
		return nil, fmt.Errorf("db_only pure_vector: %w", err)
	}
	dbFTS, err := evaluateRAGBranch(ctx, cachedRetriever, rag.ModeFTS, queries)
	if err != nil {
		return nil, fmt.Errorf("db_only pure_fts: %w", err)
	}
	dbHybrid, err := evaluateRAGBranch(ctx, cachedRetriever, rag.ModeHybrid, queries)
	if err != nil {
		return nil, fmt.Errorf("db_only hybrid_rrf: %w", err)
	}

	report := &E6ScaleReport{
		Experiment:           "E6_Scale_50k_PG16_HNSW_GIN",
		GeneratedAt:          nowUTCISO(),
		DatasetPath:          datasetPath,
		TargetRows:           scaleRows,
		BaseSeededChunks:     stats.KnowledgeChunksUpserted,
		FinalKnowledgeChunks: finalCount,
		DistinctEmbeddings:   distinctVecs,
		DistinctTSVectors:    distinctTSVs,
		EmbeddingModel:       cfg.Schema.EmbeddingModel,
		EmbeddingDimensions:  dims,
		HNSWEfSearch:         cfg.Schema.RAGHNSWEfSearch,
		BulkInsertTimeMS:     bulkInsertMS,
		HNSWBuildTimeMS:      hnswBuildMS,
		AnalyzeTimeMS:        analyzeMS,
		ExplainComparison:    explainStats,
		QueryCount:           len(queries),
		BucketCounts:         bucketCounts,
		DBOnlyLatency: E6ScaleBranchSummary{
			PureVector: dbVec,
			PureFTS:    dbFTS,
			HybridRRF:  dbHybrid,
		},
		EndToEndWithEmbedding: E6ScaleBranchSummary{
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
		// Pick evenly spaced items across the bucket.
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

func bulkInsertScaledChunks(ctx context.Context, sqlDB *sql.DB, base []baseScaleChunk, extraRows int, dims int) error {
	regions := []string{"华东仓", "华南仓", "华北仓", "西南仓", "海外直邮"}
	editions := []string{"标准版", "礼盒版", "旗舰套装", "企业专享", "校园优惠"}
	materials := []string{"铝合金机身", "亲肤硅胶", "碳纤维", "抗菌材质", "快充协议"}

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
				globalIdx := start + idx + 1
				tmpl := base[(globalIdx-1)%len(base)]
				perturbed := perturbAndNormalizeVector(tmpl.Embedding, uint64(globalIdx), 0.015, dims)
				vecLit, err := rag.FormatVectorLiteralWithDim(perturbed, dims)
				if err != nil {
					_ = tx.Rollback()
					return err
				}

				id := fmt.Sprintf("kc-scale-%05d", globalIdx)
				sourceID := fmt.Sprintf("%s-scale-%05d", tmpl.SourceID, globalIdx)
				skuCode := fmt.Sprintf("SC%05d", globalIdx)
				region := regions[globalIdx%len(regions)]
				edition := editions[(globalIdx/len(regions))%len(editions)]
				material := materials[(globalIdx/25)%len(materials)]

				title := fmt.Sprintf("%s [%s %s]", tmpl.Title, region, edition)
				content := fmt.Sprintf("%s | Variant %s (%s / %s / %s)", tmpl.Content, skuCode, region, edition, material)
				searchText := strings.TrimSpace(fmt.Sprintf("%s %s %s %s %s", tmpl.SearchText, skuCode, region, edition, material))

				var productID any
				if tmpl.ProductID.Valid {
					productID = tmpl.ProductID.String
				} else {
					productID = nil
				}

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
					id, tmpl.SourceType, sourceID, productID, skuCode,
					title, content, searchText, vecLit, tmpl.MetadataJSON,
				)
			}

			if _, err := tx.ExecContext(ctx, qb.String(), args...); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("insert batch %d..%d: %w", start, end, err)
			}
		}

		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func perturbAndNormalizeVector(base []float32, seed uint64, sigma float64, dims int) []float32 {
	if dims <= 0 || len(base) != dims {
		dims = len(base)
	}
	out := make([]float32, dims)
	var sumSq float64
	for i := 0; i < dims; i++ {
		// Deterministic Box-Muller / Irwin-Hall pseudo-Gaussian perturbation from SplitMix64.
		z := splitMix64(seed*0x9e3779b97f4a7c15 + uint64(i)*0xbf58476d1ce4e5b9 + 0x94d049bb133111eb)
		u1 := float64((z&0xffffffff)+1) / 4294967297.0
		u2 := float64(((z>>32)&0xffffffff)+1) / 4294967297.0
		gauss := math.Sqrt(-2.0*math.Log(u1)) * math.Cos(2.0*math.Pi*u2)
		val := float64(base[i]) + sigma*gauss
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

	const vectorSQL = `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
		FROM knowledge_chunks
		WHERE embedding IS NOT NULL
		  AND deleted_at IS NULL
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

	// 2. Native default PG16 Vector Top-20 plan (zero planner hack, zero dropped indexes).
	hnswLines, err := queryExplainInReadOnlyTx(ctx, sqlDB, efSearch, false, vectorSQL, probeLit, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("native hnsw explain: %w", err)
	}
	hnswJoined := strings.Join(hnswLines, "\n")
	hnswHit := strings.Contains(hnswJoined, "idx_knowledge_chunks_embedding_hnsw")
	hnswExecMS := parseExplainExecutionMS(hnswLines)
	hnswBufHit, hnswBufRead := parseExplainTopBuffers(hnswLines)
	hnswNode := findScanPlanNode(hnswLines, "Index Scan", "Seq Scan")

	// 3. Native default PG16 FTS Top-20 plan (zero planner hack).
	tokens := rag.TokenizeQuery(ftsSampleQuery)
	if len(tokens) == 0 {
		tokens = []string{"p2024001", "iphone"}
	}
	tsQuery := strings.Join(tokens, " | ")
	ftsLines, err := queryExplainLines(ctx, sqlDB, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT id, ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		  AND tsv @@ to_tsquery('simple', $1)
		ORDER BY fts_score DESC, id ASC
		LIMIT $2
	`, tsQuery, 20)
	if err != nil {
		return "", E6ScaleExplainStats{}, fmt.Errorf("native fts explain: %w", err)
	}
	ftsJoined := strings.Join(ftsLines, "\n")
	ginHit := strings.Contains(ftsJoined, "idx_knowledge_chunks_tsv")
	ftsExecMS := parseExplainExecutionMS(ftsLines)
	ftsBufHit, ftsBufRead := parseExplainTopBuffers(ftsLines)
	ftsNode := findScanPlanNode(ftsLines, "Bitmap Index Scan", "Index Scan", "Seq Scan")

	speedup := 0.0
	if hnswExecMS > 0 {
		speedup = round2(seqExecMS / hnswExecMS)
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("# PG16 Scale %d Rows EXPLAIN (ANALYZE, BUFFERS) (%s)\n", rowCount, nowUTCISO()))
	b.WriteString(fmt.Sprintf("# probe_vector_source=live_embedder (bge-small-zh-v1.5-f16, %dd) hnsw.ef_search=%d\n", dims, efSearch))
	b.WriteString("# planner_policy=native_default (NO indexes dropped for HNSW/GIN tests)\n\n")

	b.WriteString(fmt.Sprintf("## 1. 50k Full-Table SeqScan (SET LOCAL enable_indexscan=off; SET LOCAL enable_bitmapscan=off; query=%s)\n", vectorSampleQuery))
	b.WriteString(seqJoined + "\n\n")

	b.WriteString(fmt.Sprintf("## 2. 50k Vector Top-20 Native Default Plan (zero planner hack, query=%s)\n", vectorSampleQuery))
	b.WriteString(hnswJoined + "\n\n")

	b.WriteString(fmt.Sprintf("## 3. 50k FTS Top-20 Native Default Plan (zero planner hack, query=%s)\n", ftsSampleQuery))
	b.WriteString(ftsJoined + "\n")

	stats := E6ScaleExplainStats{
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
		FTSExecutionMS:          round2(ftsExecMS),
		FTSSharedHit:            ftsBufHit,
		FTSSharedRead:           ftsBufRead,
		GINNativeIndexSelected:  ginHit,
		FTSPlanNode:             ftsNode,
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
