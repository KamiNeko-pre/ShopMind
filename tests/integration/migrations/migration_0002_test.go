//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	migratepg "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/internal/agent/rag"
	"goshop/migrations"
	"goshop/tests/testutil"
)

func TestMigration0002_RoundtripIndexesAndFTS(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	gormDB := db.GetDB()

	sqlDB, err := gormDB.DB()
	require.NoError(t, err)

	driver, err := migratepg.WithInstance(sqlDB, &migratepg.Config{})
	require.NoError(t, err)

	srcDriver, err := iofs.New(migrations.Files, ".")
	require.NoError(t, err)

	m, err := migrate.NewWithInstance("iofs", srcDriver, "postgres", driver)
	require.NoError(t, err)

	// 1. Up: 0001 + 0002
	require.NoError(t, m.Migrate(2))
	ver, dirty, err := m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(2), ver)
	assert.False(t, dirty)

	// 2. Step down 1 (0002)
	require.NoError(t, m.Steps(-1))
	ver, dirty, err = m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(1), ver)
	assert.False(t, dirty)

	var kcExists bool
	require.NoError(t, gormDB.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'knowledge_chunks'
		)
	`).Scan(&kcExists).Error)
	assert.False(t, kcExists, "knowledge_chunks should be dropped after 0002 down")

	var colExists bool
	require.NoError(t, gormDB.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'coupons' AND column_name = 'assigned_user_id'
		)
	`).Scan(&colExists).Error)
	assert.False(t, colExists, "coupons.assigned_user_id should be dropped after 0002 down")

	// 3. Re-up 0002
	require.NoError(t, m.Migrate(2))
	ver, dirty, err = m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(2), ver)
	assert.False(t, dirty)

	// 4. Verify required indexes in pg_indexes
	requiredIndexes := []string{
		"idx_knowledge_chunks_embedding_hnsw",
		"idx_knowledge_chunks_tsv",
		"idx_coupons_source_proposal_id",
		"idx_agent_proposals_idempotency_key",
		"idx_agent_proposals_one_comp_coupon_per_order",
	}
	for _, idxName := range requiredIndexes {
		var exists bool
		err := gormDB.Raw(`
			SELECT EXISTS (
				SELECT 1 FROM pg_indexes
				WHERE schemaname = 'public' AND indexname = ?
			)
		`, idxName).Scan(&exists).Error
		require.NoError(t, err)
		assert.True(t, exists, "expected index %s to exist", idxName)
	}

	// 5. Insert knowledge_chunk via rag.NormalizeSKUCode & rag.BuildSearchText and verify FTS hit
	skuNorm := rag.NormalizeSKUCode("WH-1000XM5")
	searchText := rag.BuildSearchText("Sony WH-1000XM5 无线降噪耳机", "主动降噪效果极佳，夏季佩戴略闷耳")

	require.NoError(t, gormDB.Exec(`
		INSERT INTO knowledge_chunks (id, source_type, source_id, product_id, sku_code, title, content, search_text)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, "kc-test-1", "review", "rev-test-1", "prod-test-1", skuNorm, "Sony WH-1000XM5", "主动降噪效果极佳，夏季佩戴略闷耳", searchText).Error)

	for _, query := range []string{"WH-1000XM5", "wh1000xm5", "降噪耳机"} {
		tokens := rag.TokenizeQuery(query)
		require.NotEmpty(t, tokens)
		tsQuery := strings.Join(tokens, " | ")

		var hitID string
		err := gormDB.Raw(`
			SELECT id FROM knowledge_chunks
			WHERE deleted_at IS NULL AND tsv @@ to_tsquery('simple', ?)
		`, tsQuery).Scan(&hitID).Error
		require.NoError(t, err)
		assert.Equal(t, "kc-test-1", hitID, "expected FTS hit for query %q (tsquery=%q)", query, tsQuery)
	}
}

func TestMigration0008_EmbeddingDim512Roundtrip(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	gormDB := db.GetDB()

	sqlDB, err := gormDB.DB()
	require.NoError(t, err)

	driver, err := migratepg.WithInstance(sqlDB, &migratepg.Config{})
	require.NoError(t, err)

	srcDriver, err := iofs.New(migrations.Files, ".")
	require.NoError(t, err)

	m, err := migrate.NewWithInstance("iofs", srcDriver, "postgres", driver)
	require.NoError(t, err)

	assertEmbeddingColType := func(expectedType string) {
		t.Helper()
		var colType string
		err := gormDB.Raw(`
			SELECT format_type(a.atttypid, a.atttypmod)
			FROM pg_attribute a
			JOIN pg_class c ON c.oid = a.attrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public'
			  AND c.relname = 'knowledge_chunks'
			  AND a.attname = 'embedding'
			  AND NOT a.attisdropped
		`).Scan(&colType).Error
		require.NoError(t, err)
		assert.Equal(t, expectedType, colType)

		var idxExists bool
		err = gormDB.Raw(`
			SELECT EXISTS (
				SELECT 1 FROM pg_indexes
				WHERE schemaname = 'public' AND indexname = 'idx_knowledge_chunks_embedding_hnsw'
			)
		`).Scan(&idxExists).Error
		require.NoError(t, err)
		assert.True(t, idxExists)
	}

	require.NoError(t, m.Migrate(8))
	ver, dirty, err := m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(8), ver)
	assert.False(t, dirty)
	assertEmbeddingColType("vector(512)")

	require.NoError(t, m.Steps(-1))
	ver, dirty, err = m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(7), ver)
	assert.False(t, dirty)
	assertEmbeddingColType("vector(1536)")

	require.NoError(t, m.Migrate(8))
	ver, dirty, err = m.Version()
	require.NoError(t, err)
	assert.Equal(t, uint(8), ver)
	assert.False(t, dirty)
	assertEmbeddingColType("vector(512)")
}
