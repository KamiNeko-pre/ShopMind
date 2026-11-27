//go:build integration

package agent_test

import (
	"context"
	"database/sql"
	"encoding/binary"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/cmd/seed/seeder"
	"goshop/internal/agent/rag"
	"goshop/pkg/dbs"
	"goshop/tests/testutil"
)

type syntheticEmbedder struct {
	queryVectors map[string][]float32
	fallback     []float32
}

func (s *syntheticEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if vec, ok := s.queryVectors[text]; ok {
		return vec, nil
	}
	return s.fallback, nil
}

type chunkRow struct {
	ID         string
	SourceType string
	SourceID   string
	ProductID  string
	Title      string
	Content    string
}

func TestRAG_HybridSearchAndPG16Explain(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	stats, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)
	require.GreaterOrEqual(t, stats.KnowledgeChunksUpserted, 500, "expected seeded knowledge_chunks >= 500")
	t.Logf("seeded stats: products=%d reviews=%d coupons=%d knowledge_chunks=%d",
		stats.ProductsUpserted, stats.ReviewsUpserted, stats.CouponsUpserted, stats.KnowledgeChunksUpserted)

	sqlDB, err := db.GetDB().DB()
	require.NoError(t, err)

	seedSyntheticEmbeddings(ctx, t, sqlDB)

	// Query vector is placed in the headphones cluster (dims 0..1), deliberately
	// closer to WH-1000XM4 distractor than to prod-004 (WH-1000XM5) so pure vector
	// favors the distractor while hybrid RRF promotes prod-004 to #1.
	headphonesQueryVec := unitVec(map[int]float32{
		0: 0.996,
		1: 0.089,
	})
	embedder := &syntheticEmbedder{
		queryVectors: map[string][]float32{
			"索尼WH-1000XM5降噪":       headphonesQueryVec,
			"wireless anc headphones": headphonesQueryVec,
		},
		fallback: headphonesQueryVec,
	}

	retriever := rag.NewRetriever(db, embedder, rag.RetrieverConfig{})
	assert.Equal(t, rag.RetrieverConfig{
		VectorTopK:   20,
		FTSTopK:      20,
		FinalTopK:    6,
		RRFK:         60,
		HNSWEfSearch: 64,
	}, retriever.Config())

	// 1. Verify ModeVector, ModeFTS, and ModeHybrid all return non-empty hits and SearchMetrics.
	t.Run("ThreeModesAndMetrics", func(t *testing.T) {
		vecHits, vecMetrics, err := retriever.HybridSearch(ctx, "wireless anc headphones", rag.SearchOptions{
			Mode:        rag.ModeVector,
			SourceTypes: []string{rag.SourceTypeProduct},
		})
		require.NoError(t, err)
		assert.False(t, vecMetrics.VectorSkipped)
		assert.Equal(t, rag.ModeVector, vecMetrics.Mode)
		assert.Greater(t, vecMetrics.VectorCandidates, 0)
		assert.Equal(t, 0, vecMetrics.FTSCandidates)
		require.NotEmpty(t, vecHits)
		// Distractor WH-1000XM4 (prod-026) is intentionally closer in vector space.
		assert.Equal(t, "Sony WH-1000XM4", vecHits[0].Title)
		assert.Equal(t, 1, vecHits[0].VectorRank)
		assert.Equal(t, 0, vecHits[0].FTSRank)

		ftsHits, ftsMetrics, err := retriever.HybridSearch(ctx, "索尼WH-1000XM5降噪", rag.SearchOptions{
			Mode:        rag.ModeFTS,
			SourceTypes: []string{rag.SourceTypeProduct},
		})
		require.NoError(t, err)
		assert.False(t, ftsMetrics.FTSSkipped)
		assert.Equal(t, rag.ModeFTS, ftsMetrics.Mode)
		assert.Greater(t, ftsMetrics.FTSCandidates, 0)
		assert.Equal(t, 0, ftsMetrics.VectorCandidates)
		require.NotEmpty(t, ftsHits)
		assert.Equal(t, "prod-004", ftsHits[0].ProductID)
		assert.Equal(t, 1, ftsHits[0].FTSRank)
		assert.Equal(t, 0, ftsHits[0].VectorRank)
	})

	// 2. Verify ModeHybrid ranks prod-004 (WH-1000XM5) #1 on "索尼WH-1000XM5降噪".
	t.Run("HybridRanksWH1000XM5First", func(t *testing.T) {
		// Unfiltered across product + review + coupon chunks
		allHits, allMetrics, err := retriever.HybridSearch(ctx, "索尼WH-1000XM5降噪", rag.SearchOptions{
			Mode: rag.ModeHybrid,
		})
		require.NoError(t, err)
		assert.False(t, allMetrics.VectorSkipped)
		assert.False(t, allMetrics.FTSSkipped)
		assert.Greater(t, allMetrics.VectorCandidates, 0)
		assert.Greater(t, allMetrics.FTSCandidates, 0)
		require.NotEmpty(t, allHits)
		assert.Equal(t, "prod-004", allHits[0].ProductID, "expected prod-004 (WH-1000XM5) ranked #1 in unfiltered hybrid search")
		assert.Equal(t, "kc-product-prod-004", allHits[0].ID)
		assert.Greater(t, allHits[0].VectorRank, 0)
		assert.Greater(t, allHits[0].FTSRank, 0)

		// Product-filtered search
		prodHits, prodMetrics, err := retriever.HybridSearch(ctx, "索尼WH-1000XM5降噪", rag.SearchOptions{
			Mode:        rag.ModeHybrid,
			SourceTypes: []string{rag.SourceTypeProduct},
		})
		require.NoError(t, err)
		assert.Greater(t, prodMetrics.FinalHits, 0)
		require.NotEmpty(t, prodHits)
		assert.Equal(t, "prod-004", prodHits[0].ProductID)
	})

	// 3. Verify punctuation-only / empty query safely skips FTS with zero SQL error.
	t.Run("PunctuationOnlySkipsFTS", func(t *testing.T) {
		noEmbedRetriever := rag.NewRetriever(db, nil, rag.RetrieverConfig{})
		for _, q := range []string{"!!! ---", "   ", "？！。，"} {
			hits, metrics, err := noEmbedRetriever.HybridSearch(ctx, q, rag.SearchOptions{
				Mode: rag.ModeHybrid,
			})
			require.NoError(t, err)
			assert.Empty(t, hits)
			assert.True(t, metrics.VectorSkipped)
			assert.True(t, metrics.FTSSkipped)
		}

		hits, metrics, err := retriever.HybridSearch(ctx, "!!! ---", rag.SearchOptions{
			Mode: rag.ModeHybrid,
		})
		require.NoError(t, err)
		assert.True(t, metrics.FTSSkipped)
		assert.Equal(t, 0, metrics.FTSCandidates)
		assert.False(t, metrics.VectorSkipped)
		assert.NotEmpty(t, hits)
	})

	// 4. Verify ModeVector without Embedder explicitly returns error.
	t.Run("ModeVectorWithoutEmbedderErrors", func(t *testing.T) {
		noEmbedRetriever := rag.NewRetriever(db, nil, rag.RetrieverConfig{})
		_, _, err := noEmbedRetriever.HybridSearch(ctx, "headphones", rag.SearchOptions{
			Mode: rag.ModeVector,
		})
		require.ErrorIs(t, err, rag.ErrEmbedderNotConfigured)
	})

	// 5. Real EXPLAIN (ANALYZE, BUFFERS) verification for FTS GIN index and Vector HNSW partial index.
	t.Run("ExplainAnalyzeIndexes", func(t *testing.T) {
		// Refresh visibility map and planner statistics after bulk embedding updates.
		_, err := sqlDB.ExecContext(ctx, "VACUUM ANALYZE knowledge_chunks")
		require.NoError(t, err)

		tokens := rag.TokenizeQuery("索尼WH-1000XM5降噪")
		require.NotEmpty(t, tokens)
		tsQuery := strings.Join(tokens, " | ")

		// FTS default plan: after VACUUM ANALYZE, PG16 selects Bitmap Index Scan on idx_knowledge_chunks_tsv by default.
		ftsExplainDefault := runExplain(ctx, t, sqlDB, nil, `
			EXPLAIN (ANALYZE, BUFFERS)
			SELECT id, ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', $1)) AS fts_score
			FROM knowledge_chunks
			WHERE deleted_at IS NULL
			  AND tsv @@ to_tsquery('simple', $1)
			ORDER BY fts_score DESC, id ASC
			LIMIT $2
		`, tsQuery, 20)
		t.Logf("FTS DEFAULT EXPLAIN (ANALYZE, BUFFERS):\n%s", strings.Join(ftsExplainDefault, "\n"))
		assert.Contains(t, strings.Join(ftsExplainDefault, "\n"), "idx_knowledge_chunks_tsv")

		vecLit, err := rag.FormatVectorLiteral(headphonesQueryVec)
		require.NoError(t, err)

		// Vector default plan on 534 rows (honestly report Seq Scan when table fits in ~158 heap pages).
		defaultVecPlan := runExplainInReadOnlyTx(ctx, t, sqlDB, 64, false, `
			EXPLAIN (ANALYZE, BUFFERS)
			SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
			FROM knowledge_chunks
			WHERE embedding IS NOT NULL
			  AND deleted_at IS NULL
			ORDER BY embedding <=> $1::vector ASC
			LIMIT $2
		`, vecLit, 20)
		t.Logf("VECTOR DEFAULT EXPLAIN (ANALYZE, BUFFERS):\n%s", strings.Join(defaultVecPlan, "\n"))

		// Forced-index check with all indexes present (honestly shows PG16 choosing partial B-tree source index
		// cost=437.80 over HNSW cost=2140.41 at 534 rows).
		forcedWithAllIdx := runExplainInReadOnlyTx(ctx, t, sqlDB, 64, true, `
			EXPLAIN (ANALYZE, BUFFERS)
			SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
			FROM knowledge_chunks
			WHERE embedding IS NOT NULL
			  AND deleted_at IS NULL
			ORDER BY embedding <=> $1::vector ASC
			LIMIT $2
		`, vecLit, 20)
		t.Logf("VECTOR FORCED-INDEX (enable_seqscan=off, enable_bitmapscan=off) EXPLAIN (ANALYZE, BUFFERS):\n%s", strings.Join(forcedWithAllIdx, "\n"))

		// Rolled-back session removing competing partial B-tree idx_knowledge_chunks_source to prove
		// idx_knowledge_chunks_embedding_hnsw matches the partial predicate and executes Index Scan.
		hnswTx, err := sqlDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = hnswTx.Rollback() }()

		_, err = hnswTx.ExecContext(ctx, "DROP INDEX idx_knowledge_chunks_source")
		require.NoError(t, err)
		_, err = hnswTx.ExecContext(ctx, "SET LOCAL enable_seqscan = off")
		require.NoError(t, err)
		_, err = hnswTx.ExecContext(ctx, "SET LOCAL enable_bitmapscan = off")
		require.NoError(t, err)
		var appliedEf string
		require.NoError(t, hnswTx.QueryRowContext(ctx, "SELECT set_config('hnsw.ef_search', '64', true)").Scan(&appliedEf))

		hnswRows, err := hnswTx.QueryContext(ctx, `
			EXPLAIN (ANALYZE, BUFFERS)
			SELECT id, (1.0 - (embedding <=> $1::vector))::double precision AS vector_score
			FROM knowledge_chunks
			WHERE embedding IS NOT NULL
			  AND deleted_at IS NULL
			ORDER BY embedding <=> $1::vector ASC
			LIMIT $2
		`, vecLit, 20)
		require.NoError(t, err)
		var hnswPlan []string
		for hnswRows.Next() {
			var line string
			require.NoError(t, hnswRows.Scan(&line))
			hnswPlan = append(hnswPlan, line)
		}
		require.NoError(t, hnswRows.Err())
		require.NoError(t, hnswRows.Close())
		require.NoError(t, hnswTx.Rollback())

		t.Logf("VECTOR HNSW INDEX PLAN (enable_seqscan=off, enable_bitmapscan=off, without competing source btree):\n%s", strings.Join(hnswPlan, "\n"))
		assert.Contains(t, strings.Join(hnswPlan, "\n"), "idx_knowledge_chunks_embedding_hnsw")
	})
}

func seedSyntheticEmbeddings(ctx context.Context, t *testing.T, sqlDB *sql.DB) {
	t.Helper()

	rows, err := sqlDB.QueryContext(ctx, `
		SELECT id, source_type, source_id, COALESCE(product_id, ''), title, content
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		ORDER BY id ASC
	`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var chunks []chunkRow
	for rows.Next() {
		var c chunkRow
		require.NoError(t, rows.Scan(&c.ID, &c.SourceType, &c.SourceID, &c.ProductID, &c.Title, &c.Content))
		chunks = append(chunks, c)
	}
	require.NoError(t, rows.Err())
	require.GreaterOrEqual(t, len(chunks), 500)

	tx, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `UPDATE knowledge_chunks SET embedding = $1::vector WHERE id = $2`)
	require.NoError(t, err)
	defer func() { _ = stmt.Close() }()

	for _, c := range chunks {
		vec := deterministicEmbeddingForChunk(c)
		lit, err := rag.FormatVectorLiteral(vec)
		require.NoError(t, err)
		_, err = stmt.ExecContext(ctx, lit, c.ID)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func deterministicEmbeddingForChunk(c chunkRow) []float32 {
	// Keep XM4 distractor closest to headphonesQueryVec in vector space,
	// prod-004 (WH-1000XM5) product chunk immediately next, and prod-004 reviews
	// slightly offset so kc-product-prod-004 wins the hybrid RRF top spot.
	if c.SourceType == rag.SourceTypeProduct {
		switch {
		case strings.Contains(c.Title, "WH-1000XM4"):
			return unitVec(map[int]float32{0: 0.999, 1: 0.045})
		case c.ProductID == "prod-004":
			return unitVec(map[int]float32{0: 0.988, 1: 0.154})
		case strings.Contains(c.Title, "WH") || strings.Contains(c.Title, "QuietComfort") || strings.Contains(c.Title, "AirPods"):
			return unitVec(map[int]float32{0: 0.92, 1: 0.39, deterministicBucket(c.ID): 0.08})
		}
	}

	if c.SourceType == rag.SourceTypeReview && c.ProductID == "prod-004" {
		return unitVec(map[int]float32{
			0:                         0.82,
			1:                         0.45,
			deterministicBucket(c.ID): 0.35,
		})
	}

	// Deterministic pseudo-random unit vector in dimensions 16..1535 for all other chunks.
	v := make([]float32, rag.EmbeddingDimension)
	h := fnv.New64a()
	_, _ = h.Write([]byte(c.ID))
	state := h.Sum64()
	if state == 0 {
		state = 1
	}
	var sumSq float64
	for i := 16; i < 48; i++ {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		b := make([]byte, 8)
		binary.LittleEndian.PutUint64(b, state)
		val := float32(int64(state%2001)-1000) / 1000.0
		v[i] = val
		sumSq += float64(val) * float64(val)
	}
	norm := float32(math.Sqrt(sumSq))
	if norm == 0 {
		v[16] = 1
		return v
	}
	for i := 16; i < 48; i++ {
		v[i] /= norm
	}
	return v
}

func deterministicBucket(id string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return 16 + int(h.Sum32()%(rag.EmbeddingDimension-16))
}

func unitVec(components map[int]float32) []float32 {
	v := make([]float32, rag.EmbeddingDimension)
	var sumSq float64
	for idx, val := range components {
		if idx >= 0 && idx < rag.EmbeddingDimension {
			v[idx] = val
			sumSq += float64(val) * float64(val)
		}
	}
	norm := float32(math.Sqrt(sumSq))
	if norm == 0 {
		v[0] = 1
		return v
	}
	for idx := range components {
		if idx >= 0 && idx < rag.EmbeddingDimension {
			v[idx] /= norm
		}
	}
	return v
}

func runExplain(ctx context.Context, t *testing.T, sqlDB *sql.DB, setup []string, query string, args ...any) []string {
	t.Helper()
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	for _, s := range setup {
		_, err := tx.ExecContext(ctx, s)
		require.NoError(t, err)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	require.NoError(t, rows.Err())
	return lines
}

func runExplainInReadOnlyTx(
	ctx context.Context,
	t *testing.T,
	sqlDB *sql.DB,
	efSearch int,
	disableSeqScan bool,
	query string,
	args ...any,
) []string {
	t.Helper()
	tx, err := sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	var applied string
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT set_config('hnsw.ef_search', $1::text, true)", strconv.Itoa(efSearch)).Scan(&applied))
	if disableSeqScan {
		_, err := tx.ExecContext(ctx, "SET LOCAL enable_seqscan = off")
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, "SET LOCAL enable_bitmapscan = off")
		require.NoError(t, err)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	require.NoError(t, rows.Err())
	return lines
}

var _ dbs.Database
