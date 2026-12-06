package rag

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"goshop/pkg/dbs"
)

type mockDatabase struct {
	gormDB *gorm.DB
}

func (m *mockDatabase) GetDB() *gorm.DB                                             { return m.gormDB }
func (m *mockDatabase) AutoMigrate(...any) error                                    { return nil }
func (m *mockDatabase) WithTransaction(func() error) error                          { return nil }
func (m *mockDatabase) RunInTx(context.Context, func(dbs.Database) error) error     { return nil }
func (m *mockDatabase) Create(context.Context, any) error                           { return nil }
func (m *mockDatabase) CreateInBatches(context.Context, any, int) error             { return nil }
func (m *mockDatabase) Update(context.Context, any) error                           { return nil }
func (m *mockDatabase) Delete(context.Context, any, ...dbs.FindOption) error        { return nil }
func (m *mockDatabase) FindById(context.Context, string, any) error                 { return nil }
func (m *mockDatabase) FindOne(context.Context, any, ...dbs.FindOption) error       { return nil }
func (m *mockDatabase) Find(context.Context, any, ...dbs.FindOption) error          { return nil }
func (m *mockDatabase) Count(context.Context, any, *int64, ...dbs.FindOption) error { return nil }

func newMockRetrieverDB(t *testing.T) (dbs.Database, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	gormDB, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	return &mockDatabase{gormDB: gormDB}, mock
}

type stubEmbedder struct {
	vec []float32
	err error
	got string
}

func (s *stubEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	s.got = text
	if s.err != nil {
		return nil, s.err
	}
	return s.vec, nil
}

func makeTestVector(seed float32) []float32 {
	v := make([]float32, EmbeddingDimension)
	v[0] = seed
	v[1] = 0.5
	return v
}

var chunkCols = []string{
	"id", "source_type", "source_id", "product_id", "sku_code",
	"title", "content", "metadata_json", "score",
}

func TestRetrieverConfig_ZeroAndNegativeDefaults(t *testing.T) {
	assert.Equal(t, 512, EmbeddingDimension)

	rZero := NewRetriever(nil, nil, RetrieverConfig{})
	assert.Equal(t, RetrieverConfig{
		VectorTopK:          20,
		FTSTopK:             20,
		FinalTopK:           6,
		RRFK:                60,
		HNSWEfSearch:        64,
		EmbeddingDimensions: 512,
	}, rZero.Config())

	rNeg := NewRetriever(nil, nil, RetrieverConfig{
		VectorTopK:          -5,
		FTSTopK:             0,
		FinalTopK:           10,
		RRFK:                -1,
		HNSWEfSearch:        0,
		EmbeddingDimensions: -1,
	})
	assert.Equal(t, RetrieverConfig{
		VectorTopK:          20,
		FTSTopK:             20,
		FinalTopK:           10,
		RRFK:                60,
		HNSWEfSearch:        64,
		EmbeddingDimensions: 512,
	}, rNeg.Config())

	rCustom := NewRetriever(nil, nil, RetrieverConfig{
		EmbeddingDimensions: 1536,
	})
	assert.Equal(t, 1536, rCustom.Config().EmbeddingDimensions)
}

func TestFormatVectorLiteral_ValidationAndFormatting(t *testing.T) {
	_, err := FormatVectorLiteral(nil)
	require.ErrorIs(t, err, ErrInvalidEmbeddingDimension)

	_, err = FormatVectorLiteral([]float32{0.1, 0.2, 0.3})
	require.ErrorIs(t, err, ErrInvalidEmbeddingDimension)

	nanVec := makeTestVector(1)
	nanVec[100] = float32(math.NaN())
	_, err = FormatVectorLiteral(nanVec)
	require.ErrorIs(t, err, ErrInvalidEmbeddingValue)

	infVec := makeTestVector(1)
	infVec[200] = float32(math.Inf(1))
	_, err = FormatVectorLiteral(infVec)
	require.ErrorIs(t, err, ErrInvalidEmbeddingValue)

	valid := makeTestVector(0.25)
	lit, err := FormatVectorLiteral(valid)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(lit, "[0.25,0.5,"))
	assert.True(t, strings.HasSuffix(lit, ",0]"))
	assert.Equal(t, EmbeddingDimension-1, strings.Count(lit, ","))
}

func TestFuseRRF_MathDualHitAndDeterministicTieBreak(t *testing.T) {
	vecHits := []ChunkHit{
		{ID: "chunk-vec-only", SourceType: "product", Title: "Vec Only", VectorScore: 0.99, MetadataJSON: json.RawMessage(`{"k":"v1"}`)},
		{ID: "chunk-dual", SourceType: "product", Title: "Dual Hit", VectorScore: 0.91, MetadataJSON: json.RawMessage(`{"k":"dual"}`)},
		{ID: "chunk-tie-b", SourceType: "review", Title: "Tie B", VectorScore: 0.85},
	}
	ftsHits := []ChunkHit{
		{ID: "chunk-fts-only", SourceType: "product", Title: "FTS Only", FTSScore: 0.88},
		{ID: "chunk-dual", SourceType: "product", Title: "Dual Hit", FTSScore: 0.72},
		{ID: "chunk-tie-a", SourceType: "review", Title: "Tie A", FTSScore: 0.60},
	}

	fused := FuseRRF(vecHits, ftsHits, 60, 6)
	require.Len(t, fused, 5)

	// Dual hit at (vecRank=2, ftsRank=2): 2/(60+2) = 0.032258... > single rank 1: 1/61 = 0.016393...
	assert.Equal(t, "chunk-dual", fused[0].ID)
	assert.Equal(t, 2, fused[0].VectorRank)
	assert.Equal(t, 2, fused[0].FTSRank)
	assert.InDelta(t, 2.0/62.0, fused[0].RRFScore, 1e-12)
	assert.InDelta(t, 0.91, fused[0].VectorScore, 1e-12)
	assert.InDelta(t, 0.72, fused[0].FTSScore, 1e-12)
	assert.JSONEq(t, `{"k":"dual"}`, string(fused[0].MetadataJSON))

	// Rank-1 single-branch ties: "chunk-fts-only" < "chunk-vec-only" lexicographically.
	assert.Equal(t, "chunk-fts-only", fused[1].ID)
	assert.Equal(t, 0, fused[1].VectorRank)
	assert.Equal(t, 1, fused[1].FTSRank)
	assert.InDelta(t, 1.0/61.0, fused[1].RRFScore, 1e-12)

	assert.Equal(t, "chunk-vec-only", fused[2].ID)
	assert.Equal(t, 1, fused[2].VectorRank)
	assert.Equal(t, 0, fused[2].FTSRank)
	assert.InDelta(t, 1.0/61.0, fused[2].RRFScore, 1e-12)

	// Rank-3 single-branch ties: "chunk-tie-a" < "chunk-tie-b" lexicographically.
	assert.Equal(t, "chunk-tie-a", fused[3].ID)
	assert.Equal(t, "chunk-tie-b", fused[4].ID)
	assert.InDelta(t, 1.0/63.0, fused[3].RRFScore, 1e-12)
	assert.Equal(t, fused[3].RRFScore, fused[4].RRFScore)

	// FinalTopK truncation
	top2 := FuseRRF(vecHits, ftsHits, 60, 2)
	require.Len(t, top2, 2)
	assert.Equal(t, "chunk-dual", top2[0].ID)
	assert.Equal(t, "chunk-fts-only", top2[1].ID)
}

func TestHybridSearch_ValidationErrors(t *testing.T) {
	ctx := context.Background()

	rNilDB := NewRetriever(nil, nil, RetrieverConfig{})
	_, _, err := rNilDB.HybridSearch(ctx, "headphones", SearchOptions{Mode: ModeFTS})
	require.ErrorIs(t, err, ErrNilDatabase)

	db, _ := newMockRetrieverDB(t)
	rNoEmbed := NewRetriever(db, nil, RetrieverConfig{})

	_, _, err = rNoEmbed.HybridSearch(ctx, "headphones", SearchOptions{Mode: ModeVector})
	require.ErrorIs(t, err, ErrEmbedderNotConfigured)

	_, _, err = rNoEmbed.HybridSearch(ctx, "headphones", SearchOptions{Mode: SearchMode("bm25")})
	require.ErrorIs(t, err, ErrInvalidSearchMode)

	rBadDim := NewRetriever(db, &stubEmbedder{vec: []float32{0.1, 0.2}}, RetrieverConfig{})
	_, _, err = rBadDim.HybridSearch(ctx, "headphones", SearchOptions{Mode: ModeVector})
	require.ErrorIs(t, err, ErrInvalidEmbeddingDimension)

	rEmbedErr := NewRetriever(db, &stubEmbedder{err: errors.New("upstream 503")}, RetrieverConfig{})
	_, _, err = rEmbedErr.HybridSearch(ctx, "headphones", SearchOptions{Mode: ModeVector})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upstream 503")
}

func TestHybridSearch_EmptyOrPunctuationQuerySkipsFTS(t *testing.T) {
	db, mock := newMockRetrieverDB(t)
	r := NewRetriever(db, nil, RetrieverConfig{})

	for _, q := range []string{"", "   ", "!!! ---", "？！。，"} {
		hits, metrics, err := r.HybridSearch(context.Background(), q, SearchOptions{Mode: ModeFTS})
		require.NoError(t, err)
		assert.Empty(t, hits)
		assert.True(t, metrics.FTSSkipped)
		assert.Equal(t, 0, metrics.FTSCandidates)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestHybridSearch_HybridWithoutEmbedderFallsBackToFTS(t *testing.T) {
	db, mock := newMockRetrieverDB(t)
	r := NewRetriever(db, nil, RetrieverConfig{})

	rows := sqlmock.NewRows(chunkCols).
		AddRow("kc-product-prod-004", "product", "prod-004", "prod-004", "wh1000xm5 wh 1000xm5",
			"Sony WH-1000XM5", "Flagship ANC", `{"product_code":"P2024004"}`, 0.92)

	expectedTSQuery := "索尼 | wh1000xm5 | wh | 1000xm5 | 降噪"
	mock.ExpectQuery(`SELECT id, source_type, source_id.*ts_rank_cd\('\{0\.1,0\.2,0\.4,0\.8\}', tsv, to_tsquery\('simple', \$1\)\).*WHERE deleted_at IS NULL\s+AND source_type IN \(\$2, \$3\)\s+AND tsv @@ to_tsquery\('simple', \$1\)\s+ORDER BY fts_score DESC, id ASC\s+LIMIT \$4`).
		WithArgs(expectedTSQuery, "product", "review", 20).
		WillReturnRows(rows)

	hits, metrics, err := r.HybridSearch(context.Background(), "索尼WH-1000XM5降噪", SearchOptions{
		Mode:        ModeHybrid,
		SourceTypes: []string{"product", "review", "product", "  "},
	})
	require.NoError(t, err)
	assert.True(t, metrics.VectorSkipped)
	assert.False(t, metrics.FTSSkipped)
	assert.Equal(t, 1, metrics.FTSCandidates)
	assert.Equal(t, 1, metrics.FinalHits)
	require.Len(t, hits, 1)
	assert.Equal(t, "kc-product-prod-004", hits[0].ID)
	assert.Equal(t, 1, hits[0].FTSRank)
	assert.Equal(t, 0, hits[0].VectorRank)
	assert.InDelta(t, 1.0/61.0, hits[0].RRFScore, 1e-12)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestHybridSearch_EmbeddingFailureFallsBackToFTS(t *testing.T) {
	tests := map[string]*stubEmbedder{
		"upstream unavailable": {err: errors.New("embedding unavailable")},
		"wrong dimensions":     {vec: []float32{1}},
	}
	for name, embedder := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockRetrieverDB(t)
			retriever := NewRetriever(db, embedder, RetrieverConfig{})
			mock.ExpectQuery(`FROM knowledge_chunks`).
				WithArgs("headphone", 20).
				WillReturnRows(sqlmock.NewRows(chunkCols).
					AddRow("kc-product-headphone", "product", "headphone", "headphone", "", "Headphone", "Wired", `{}`, 0.9))
			hits, metrics, err := retriever.HybridSearch(context.Background(), "headphone", SearchOptions{})
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.Equal(t, "headphone", hits[0].SourceID)
			assert.True(t, metrics.VectorSkipped)
			assert.Equal(t, 1, metrics.FTSCandidates)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestHybridSearch_VectorSetsReadOnlyTxAndHNSWEfSearch(t *testing.T) {
	db, mock := newMockRetrieverDB(t)
	vec := makeTestVector(0.8)
	vecLit, err := FormatVectorLiteral(vec)
	require.NoError(t, err)

	r := NewRetriever(db, &stubEmbedder{vec: vec}, RetrieverConfig{
		HNSWEfSearch: 80,
		VectorTopK:   12,
		FinalTopK:    5,
	})

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
		WithArgs("80").
		WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("80"))

	rows := sqlmock.NewRows(chunkCols).
		AddRow("kc-product-prod-004", "product", "prod-004", "prod-004", "p2024004",
			"Sony WH-1000XM5", "Flagship ANC", `{}`, 0.96).
		AddRow("kc-coupon-cpn-001", "coupon", "cpn-001", "", "save20",
			"Coupon SAVE20", "$20 off", `{}`, 0.55)

	mock.ExpectQuery(`SELECT id, source_type, source_id.*WHERE embedding IS NOT NULL\s+AND deleted_at IS NULL\s+AND \(source_type <> 'coupon' OR source_id = ANY\(ARRAY\(.*FROM coupons c.*\)\)\)\s+ORDER BY embedding <=> \$1::vector ASC\s+LIMIT \$2`).
		WithArgs(driver.Value(vecLit), 12).
		WillReturnRows(rows)
	mock.ExpectCommit()

	hits, metrics, err := r.HybridSearch(context.Background(), "wireless anc headphones", SearchOptions{
		Mode: ModeVector,
	})
	require.NoError(t, err)
	assert.False(t, metrics.VectorSkipped)
	assert.Equal(t, 2, metrics.VectorCandidates)
	require.Len(t, hits, 2)
	assert.Equal(t, "kc-product-prod-004", hits[0].ID)
	assert.Equal(t, 1, hits[0].VectorRank)
	assert.InDelta(t, 0.96, hits[0].VectorScore, 1e-12)
	assert.Equal(t, "", hits[1].ProductID)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestHybridSearch_FullHybridRRFMerge(t *testing.T) {
	db, mock := newMockRetrieverDB(t)
	mock.MatchExpectationsInOrder(false)
	vec := makeTestVector(0.9)
	vecLit, err := FormatVectorLiteral(vec)
	require.NoError(t, err)

	r := NewRetriever(db, &stubEmbedder{vec: vec}, RetrieverConfig{})

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
		WithArgs("64").
		WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("64"))
	mock.ExpectQuery(`FROM knowledge_chunks`).
		WithArgs(vecLit, 20).
		WillReturnRows(sqlmock.NewRows(chunkCols).
			AddRow("kc-xm4", "product", "prod-026", "prod-026", "p2024026", "Sony WH-1000XM4", "Prev gen", `{}`, 0.98).
			AddRow("kc-xm5", "product", "prod-004", "prod-004", "p2024004", "Sony WH-1000XM5", "Latest", `{}`, 0.97))
	mock.ExpectCommit()

	mock.ExpectQuery(`FROM knowledge_chunks`).
		WithArgs("wh1000xm5 | wh | 1000xm5", 20).
		WillReturnRows(sqlmock.NewRows(chunkCols).
			AddRow("kc-xm5", "product", "prod-004", "prod-004", "p2024004", "Sony WH-1000XM5", "Latest", `{}`, 0.90))

	hits, metrics, err := r.HybridSearch(context.Background(), "WH-1000XM5", SearchOptions{Mode: ModeHybrid})
	require.NoError(t, err)
	assert.Equal(t, 2, metrics.VectorCandidates)
	assert.Equal(t, 1, metrics.FTSCandidates)
	assert.Equal(t, 2, metrics.FinalHits)
	require.Len(t, hits, 2)
	// Dual hit kc-xm5 (vec rank 2 + fts rank 1) beats vec-only kc-xm4 (vec rank 1).
	assert.Equal(t, "kc-xm5", hits[0].ID)
	assert.Equal(t, 2, hits[0].VectorRank)
	assert.Equal(t, 1, hits[0].FTSRank)
	assert.Equal(t, "kc-xm4", hits[1].ID)
	assert.Equal(t, 1, hits[1].VectorRank)
	assert.Equal(t, 0, hits[1].FTSRank)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestShouldApplyCouponFilter(t *testing.T) {
	assert.True(t, shouldApplyCouponFilter(nil))
	assert.True(t, shouldApplyCouponFilter([]string{}))
	assert.True(t, shouldApplyCouponFilter([]string{SourceTypeCoupon}))
	assert.True(t, shouldApplyCouponFilter([]string{SourceTypeProduct, SourceTypeCoupon}))

	assert.False(t, shouldApplyCouponFilter([]string{SourceTypeProduct}))
	assert.False(t, shouldApplyCouponFilter([]string{SourceTypeReview}))
	assert.False(t, shouldApplyCouponFilter([]string{SourceTypeProduct, SourceTypeReview}))
}

func TestHybridSearch_CouponFilterOnlyWhenNeeded(t *testing.T) {
	t.Run("VectorProductOnlySkipsCouponSubquery", func(t *testing.T) {
		db, mock := newMockRetrieverDB(t)
		vec := makeTestVector(0.7)
		vecLit, err := FormatVectorLiteral(vec)
		require.NoError(t, err)

		r := NewRetriever(db, &stubEmbedder{vec: vec}, RetrieverConfig{})
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
			WithArgs("64").
			WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("64"))
		mock.ExpectQuery(`SELECT id, source_type, source_id.*WHERE embedding IS NOT NULL\s+AND deleted_at IS NULL\s+AND source_type IN \(\$2\)\s+ORDER BY embedding <=> \$1::vector ASC\s+LIMIT \$3`).
			WithArgs(driver.Value(vecLit), "product", 20).
			WillReturnRows(sqlmock.NewRows(chunkCols).
				AddRow("kc-product-prod-004", "product", "prod-004", "prod-004", "p2024004", "Sony WH-1000XM5", "ANC", `{}`, 0.95))
		mock.ExpectCommit()

		hits, _, err := r.HybridSearch(context.Background(), "anc", SearchOptions{
			Mode:        ModeVector,
			SourceTypes: []string{SourceTypeProduct},
		})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("VectorCouponIncludedAppliesCouponSubquery", func(t *testing.T) {
		db, mock := newMockRetrieverDB(t)
		vec := makeTestVector(0.7)
		vecLit, err := FormatVectorLiteral(vec)
		require.NoError(t, err)

		r := NewRetriever(db, &stubEmbedder{vec: vec}, RetrieverConfig{})
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
			WithArgs("64").
			WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("64"))
		mock.ExpectQuery(`SELECT id, source_type, source_id.*WHERE embedding IS NOT NULL\s+AND deleted_at IS NULL\s+AND source_type IN \(\$2\)\s+AND \(source_type <> 'coupon' OR source_id = ANY\(ARRAY\(.*FROM coupons c.*\)\)\)\s+ORDER BY embedding <=> \$1::vector ASC\s+LIMIT \$3`).
			WithArgs(driver.Value(vecLit), "coupon", 20).
			WillReturnRows(sqlmock.NewRows(chunkCols).
				AddRow("kc-coupon-1", "coupon", "coupon-save10-50", "", "save10_50", "Coupon SAVE10_50", "$10 off", `{}`, 0.91))
		mock.ExpectCommit()

		hits, _, err := r.HybridSearch(context.Background(), "discount", SearchOptions{
			Mode:        ModeVector,
			SourceTypes: []string{SourceTypeCoupon},
		})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestHybridSearch_CustomEmbeddingDimensions(t *testing.T) {
	db, mock := newMockRetrieverDB(t)
	vec1536 := make([]float32, 1536)
	vec1536[0] = 0.6
	vecLit, err := FormatVectorLiteralWithDim(vec1536, 1536)
	require.NoError(t, err)

	r := NewRetriever(db, &stubEmbedder{vec: vec1536}, RetrieverConfig{
		EmbeddingDimensions: 1536,
	})

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
		WithArgs("64").
		WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("64"))
	mock.ExpectQuery(`FROM knowledge_chunks`).
		WithArgs(driver.Value(vecLit), 20).
		WillReturnRows(sqlmock.NewRows(chunkCols).
			AddRow("kc-product-prod-004", "product", "prod-004", "prod-004", "p2024004", "Sony WH-1000XM5", "ANC", `{}`, 0.95))
	mock.ExpectCommit()

	hits, _, err := r.HybridSearch(context.Background(), "anc", SearchOptions{Mode: ModeVector})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.NoError(t, mock.ExpectationsWereMet())

	// 512-dim vector must be rejected when Retriever is configured for 1536 dims.
	rMismatch := NewRetriever(db, &stubEmbedder{vec: makeTestVector(0.5)}, RetrieverConfig{
		EmbeddingDimensions: 1536,
	})
	_, _, err = rMismatch.HybridSearch(context.Background(), "anc", SearchOptions{Mode: ModeVector})
	require.ErrorIs(t, err, ErrInvalidEmbeddingDimension)
}

type concurrentStubEmbedder struct {
	vec   []float32
	delay time.Duration
}

func (c *concurrentStubEmbedder) Embed(ctx context.Context, _ string) ([]float32, error) {
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.vec, nil
}

type rendezvousEmbedder struct {
	vec        []float32
	vecStarted chan struct{}
	ftsStarted chan struct{}
	vecOnce    sync.Once
}

func (e *rendezvousEmbedder) Embed(ctx context.Context, _ string) ([]float32, error) {
	e.vecOnce.Do(func() { close(e.vecStarted) })
	select {
	case <-e.ftsStarted:
		return e.vec, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type rendezvousConnector struct {
	ftsStarted chan struct{}
	vecStarted chan struct{}
	ftsOnce    *sync.Once
}

func (c *rendezvousConnector) Connect(_ context.Context) (driver.Conn, error) {
	return &rendezvousConn{
		ftsStarted: c.ftsStarted,
		vecStarted: c.vecStarted,
		ftsOnce:    c.ftsOnce,
	}, nil
}

func (c *rendezvousConnector) Driver() driver.Driver { return nil }

type rendezvousConn struct {
	ftsStarted chan struct{}
	vecStarted chan struct{}
	ftsOnce    *sync.Once
}

func (c *rendezvousConn) Prepare(_ string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *rendezvousConn) Close() error                          { return nil }
func (c *rendezvousConn) Begin() (driver.Tx, error)             { return &rendezvousTx{}, nil }
func (c *rendezvousConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return &rendezvousTx{}, nil
}
func (c *rendezvousConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "set_config") {
		return &rendezvousRows{
			cols: []string{"set_config"},
			data: [][]driver.Value{{"64"}},
		}, nil
	}
	if strings.Contains(query, "ts_rank_cd") {
		c.ftsOnce.Do(func() { close(c.ftsStarted) })
		select {
		case <-c.vecStarted:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &rendezvousRows{
			cols: chunkCols,
			data: [][]driver.Value{{"kc-product-prod-030", "product", "prod-030", "prod-030", "p2024030", "Sony Audio", "Spec", `{}`, 0.80}},
		}, nil
	}
	return &rendezvousRows{
		cols: chunkCols,
		data: [][]driver.Value{{"kc-product-prod-030", "product", "prod-030", "prod-030", "p2024030", "Sony Audio", "Spec", `{}`, 0.91}},
	}, nil
}

type rendezvousTx struct{}

func (t *rendezvousTx) Commit() error   { return nil }
func (t *rendezvousTx) Rollback() error { return nil }

type rendezvousRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *rendezvousRows) Columns() []string { return r.cols }
func (r *rendezvousRows) Close() error      { return nil }
func (r *rendezvousRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestHybridSearch_ConcurrentDualBranchExecution(t *testing.T) {
	vec := makeTestVector(0.85)
	vecLit, err := FormatVectorLiteral(vec)
	require.NoError(t, err)

	// Verify vector and FTS branches execute concurrently via a deterministic rendezvous barrier
	// (no fragile wall-clock timing assertion under -race/CPU contention).
	t.Run("ParallelBranchRendezvous", func(t *testing.T) {
		vecStarted := make(chan struct{})
		ftsStarted := make(chan struct{})
		var ftsOnce sync.Once

		wrappedSQLDB := sql.OpenDB(&rendezvousConnector{
			ftsStarted: ftsStarted,
			vecStarted: vecStarted,
			ftsOnce:    &ftsOnce,
		})
		t.Cleanup(func() { _ = wrappedSQLDB.Close() })

		gormDB, err := gorm.Open(postgres.New(postgres.Config{Conn: wrappedSQLDB}), &gorm.Config{
			SkipDefaultTransaction: true,
		})
		require.NoError(t, err)

		r := NewRetriever(&mockDatabase{gormDB: gormDB}, &rendezvousEmbedder{
			vec:        vec,
			vecStarted: vecStarted,
			ftsStarted: ftsStarted,
		}, RetrieverConfig{})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		hits, metrics, err := r.HybridSearch(ctx, "P2024030", SearchOptions{Mode: ModeHybrid})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.False(t, metrics.VectorSkipped)
		assert.False(t, metrics.FTSSkipped)
		assert.Equal(t, 1, hits[0].VectorRank)
		assert.Equal(t, 1, hits[0].FTSRank)
	})

	// Hammer HybridSearch concurrently across goroutines under -race.
	t.Run("ConcurrentCallersRaceFree", func(t *testing.T) {
		const workers = 8
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				db, mock := newMockRetrieverDB(t)
				mock.MatchExpectationsInOrder(false)
				r := NewRetriever(db, &concurrentStubEmbedder{vec: vec}, RetrieverConfig{})

				mock.ExpectBegin()
				mock.ExpectQuery(`SELECT set_config\('hnsw\.ef_search', \$1::text, true\)`).
					WithArgs("64").
					WillReturnRows(sqlmock.NewRows([]string{"set_config"}).AddRow("64"))
				mock.ExpectQuery(`FROM knowledge_chunks`).
					WithArgs(vecLit, 20).
					WillReturnRows(sqlmock.NewRows(chunkCols).
						AddRow("kc-product-prod-002", "product", "prod-002", "prod-002", "p2024002", "Distractor", "Phone", `{}`, 0.72))
				mock.ExpectCommit()

				mock.ExpectQuery(`FROM knowledge_chunks`).
					WithArgs("p2024030", 20).
					WillReturnRows(sqlmock.NewRows(chunkCols).
						AddRow("kc-product-prod-030", "product", "prod-030", "prod-030", "p2024030", "Target", "Spec", `{}`, 0.90))

				hits, _, searchErr := r.HybridSearch(context.Background(), "P2024030", SearchOptions{Mode: ModeHybrid})
				require.NoError(t, searchErr)
				require.NotEmpty(t, hits)
				assert.Equal(t, "kc-product-prod-030", hits[0].ID)
				require.NoError(t, mock.ExpectationsWereMet())
			}()
		}
		wg.Wait()
	})
}

func TestFuseRRFWeighted_ExactSKUOutranksSmallerIDVectorDistractor(t *testing.T) {
	t.Run("ExactSKUBeatsSmallerIDVectorOnlyDistractor", func(t *testing.T) {
		vecHits := []ChunkHit{
			{ID: "kc-product-prod-002", SourceType: "product", SourceID: "prod-002", SKUCode: "p2024002", VectorScore: 0.65},
		}
		ftsHits := []ChunkHit{
			{ID: "kc-product-prod-030", SourceType: "product", SourceID: "prod-030", SKUCode: "p2024030", FTSScore: 0.80},
		}

		fused := FuseRRFWeighted(vecHits, ftsHits, "查询型号 P2024-030 的价格与规格", 60, 6)
		require.Len(t, fused, 2)
		assert.Equal(t, "kc-product-prod-030", fused[0].ID)
		assert.Equal(t, "kc-product-prod-002", fused[1].ID)
	})

	t.Run("ExactSKUBeatsSeriesCrossMatchDistractor", func(t *testing.T) {
		vecHits := []ChunkHit{
			{ID: "kc-product-prod-004", SourceType: "product", SourceID: "prod-004", SKUCode: "p2024004", VectorScore: 0.90},
			{ID: "kc-product-prod-025", SourceType: "product", SourceID: "prod-025", SKUCode: "p2024025", VectorScore: 0.85},
			{ID: "kc-product-prod-027", SourceType: "product", SourceID: "prod-027", SKUCode: "p2024027", VectorScore: 0.82},
		}
		ftsHits := []ChunkHit{
			{ID: "kc-product-prod-027", SourceType: "product", SourceID: "prod-027", SKUCode: "p2024027", FTSScore: 1.20},
			{ID: "kc-product-prod-004", SourceType: "product", SourceID: "prod-004", SKUCode: "p2024004", FTSScore: 0.40},
		}

		fused := FuseRRFWeighted(vecHits, ftsHits, "Sony-WF-1000XM5 P2024027", 60, 6)
		require.NotEmpty(t, fused)
		assert.Equal(t, "kc-product-prod-027", fused[0].ID)
	})

	t.Run("TieBreaksByNormalizedRankThenSameDimensionScore", func(t *testing.T) {
		vecHits := []ChunkHit{
			{ID: "kc-product-prod-090", SourceType: "product", SourceID: "prod-090", SKUCode: "p2024090", VectorScore: 0.72},
		}
		ftsHits := []ChunkHit{
			// Unbounded ts_rank_cd score (3.50) must NOT be compared directly against cosine similarity (0.72).
			{ID: "kc-product-prod-010", SourceType: "product", SourceID: "prod-010", SKUCode: "p2024010", FTSScore: 3.50},
		}

		fused := FuseRRFWeighted(vecHits, ftsHits, "WH-1000XM5", 60, 6)
		require.Len(t, fused, 2)
		assert.Equal(t, "kc-product-prod-090", fused[0].ID)
		assert.Equal(t, "kc-product-prod-010", fused[1].ID)
	})
}

func TestFuseRRFWeighted_NaturalLanguageSemanticAndFTSNoise(t *testing.T) {
	t.Run("VectorTop1NotOverturnedByFlatFTSTemplateNoise", func(t *testing.T) {
		vecHits := []ChunkHit{
			{ID: "kc-review-rev-043-1", SourceType: "review", SourceID: "rev-043-1", VectorScore: 0.84},
			{ID: "kc-review-rev-044-1", SourceType: "review", SourceID: "rev-044-1", VectorScore: 0.78},
			{ID: "kc-review-rev-045-1", SourceType: "review", SourceID: "rev-045-1", VectorScore: 0.76},
			{ID: "kc-review-rev-046-1", SourceType: "review", SourceID: "rev-046-1", VectorScore: 0.75},
			{ID: "kc-review-rev-047-1", SourceType: "review", SourceID: "rev-047-1", VectorScore: 0.74},
			{ID: "kc-review-rev-001-1", SourceType: "review", SourceID: "rev-001-1", VectorScore: 0.71},
		}
		// Six wrong-SKU template reviews tie near maxFTSScore.
		ftsHits := []ChunkHit{
			{ID: "kc-review-rev-001-1", SourceType: "review", SourceID: "rev-001-1", FTSScore: 0.80},
			{ID: "kc-review-rev-046-1", SourceType: "review", SourceID: "rev-046-1", FTSScore: 0.80},
			{ID: "kc-review-rev-047-1", SourceType: "review", SourceID: "rev-047-1", FTSScore: 0.80},
			{ID: "kc-review-rev-050-1", SourceType: "review", SourceID: "rev-050-1", FTSScore: 0.80},
			{ID: "kc-review-rev-051-1", SourceType: "review", SourceID: "rev-051-1", FTSScore: 0.80},
			{ID: "kc-review-rev-052-1", SourceType: "review", SourceID: "rev-052-1", FTSScore: 0.80},
		}

		fused := FuseRRFWeighted(vecHits, ftsHits, "戴尔二十七寸四K办公显示器做工质感怎样", 60, 6)
		require.NotEmpty(t, fused)
		assert.Equal(t, "kc-review-rev-043-1", fused[0].ID)
	})

	t.Run("DiscriminativeDualHitPromotesVector2To4ToFirst", func(t *testing.T) {
		vecHits := []ChunkHit{
			{ID: "kc-coupon-save25-120", SourceType: "coupon", SourceID: "coupon-save25-120", VectorScore: 0.83},
			{ID: "kc-coupon-save45-200", SourceType: "coupon", SourceID: "coupon-save45-200", VectorScore: 0.81},
			{ID: "kc-coupon-save10-50", SourceType: "coupon", SourceID: "coupon-save10-50", VectorScore: 0.79},
		}
		ftsHits := []ChunkHit{
			{ID: "kc-coupon-save10-50", SourceType: "coupon", SourceID: "coupon-save10-50", FTSScore: 2.40},
			// Weak FTS tail below relative discrimination threshold (0.80 < 0.65 * 2.40).
			{ID: "kc-coupon-save25-120", SourceType: "coupon", SourceID: "coupon-save25-120", FTSScore: 0.80},
		}

		fused := FuseRRFWeighted(vecHits, ftsHits, "订单金额刚满五十美元想直接立减十块钱有什么公开券可用", 60, 6)
		require.Len(t, fused, 3)
		assert.Equal(t, "kc-coupon-save10-50", fused[0].ID)
	})
}
