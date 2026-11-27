package rag

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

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

func (m *mockDatabase) GetDB() *gorm.DB                                                   { return m.gormDB }
func (m *mockDatabase) AutoMigrate(...any) error                                          { return nil }
func (m *mockDatabase) WithTransaction(func() error) error                                { return nil }
func (m *mockDatabase) RunInTx(context.Context, func(dbs.Database) error) error           { return nil }
func (m *mockDatabase) Create(context.Context, any) error                                 { return nil }
func (m *mockDatabase) CreateInBatches(context.Context, any, int) error                   { return nil }
func (m *mockDatabase) Update(context.Context, any) error                                 { return nil }
func (m *mockDatabase) Delete(context.Context, any, ...dbs.FindOption) error              { return nil }
func (m *mockDatabase) FindById(context.Context, string, any) error                       { return nil }
func (m *mockDatabase) FindOne(context.Context, any, ...dbs.FindOption) error             { return nil }
func (m *mockDatabase) Find(context.Context, any, ...dbs.FindOption) error                { return nil }
func (m *mockDatabase) Count(context.Context, any, *int64, ...dbs.FindOption) error       { return nil }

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
	rZero := NewRetriever(nil, nil, RetrieverConfig{})
	assert.Equal(t, RetrieverConfig{
		VectorTopK:   20,
		FTSTopK:      20,
		FinalTopK:    6,
		RRFK:         60,
		HNSWEfSearch: 64,
	}, rZero.Config())

	rNeg := NewRetriever(nil, nil, RetrieverConfig{
		VectorTopK:   -5,
		FTSTopK:      0,
		FinalTopK:    10,
		RRFK:         -1,
		HNSWEfSearch: 0,
	})
	assert.Equal(t, RetrieverConfig{
		VectorTopK:   20,
		FTSTopK:      20,
		FinalTopK:    10,
		RRFK:         60,
		HNSWEfSearch: 64,
	}, rNeg.Config())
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
	_, _, err = rEmbedErr.HybridSearch(ctx, "headphones", SearchOptions{Mode: ModeHybrid})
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

	mock.ExpectQuery(`SELECT id, source_type, source_id.*WHERE embedding IS NOT NULL\s+AND deleted_at IS NULL\s+ORDER BY embedding <=> \$1::vector ASC\s+LIMIT \$2`).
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
