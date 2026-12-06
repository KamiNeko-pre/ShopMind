package seeder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/internal/agent/rag"
)

func TestSeedProductsIntegrity(t *testing.T) {
	products := seedProducts()
	require.Len(t, products, 125)

	seenIDs := make(map[string]struct{}, len(products))
	seenCodes := make(map[string]struct{}, len(products))
	seenNames := make(map[string]struct{}, len(products))
	catCounts := make(map[string]int)

	minPrice := products[0].Price
	maxPrice := products[0].Price

	for _, p := range products {
		require.NotEmpty(t, p.ID)
		require.NotEmpty(t, p.Code)
		require.NotEmpty(t, p.Name)
		require.Greater(t, p.Price, 0.0, "product %s must have positive price", p.ID)
		require.Greater(t, p.StockQuantity, 0, "product %s must have positive stock", p.ID)

		_, dupID := seenIDs[p.ID]
		assert.False(t, dupID, "duplicate product id: %s", p.ID)
		seenIDs[p.ID] = struct{}{}

		_, dupCode := seenCodes[p.Code]
		assert.False(t, dupCode, "duplicate product code: %s", p.Code)
		seenCodes[p.Code] = struct{}{}

		_, dupName := seenNames[p.Name]
		assert.False(t, dupName, "duplicate product name: %s", p.Name)
		seenNames[p.Name] = struct{}{}

		catCounts[p.CategoryID]++
		if p.Price < minPrice {
			minPrice = p.Price
		}
		if p.Price > maxPrice {
			maxPrice = p.Price
		}
	}

	assert.Equal(t, 12.99, minPrice)
	assert.Equal(t, 1599.99, maxPrice)
	assert.Len(t, catCounts, 6)

	requiredDistractors := []string{
		"Sony WH-1000XM5",
		"Sony WH-1000XM4",
		"Sony WF-1000XM5",
		"Garmin Forerunner 265",
		"Garmin Forerunner 255",
		"Nike Pegasus 40",
		"Nike Pegasus Trail 4",
		"Anker Prime 100W",
		"Anker Nano 65W",
		"Logitech MX Master 3S",
		"Logitech MX Anywhere 3S",
	}
	for _, name := range requiredDistractors {
		_, ok := seenNames[name]
		assert.True(t, ok, "missing required distractor SKU: %s", name)
	}
}

func TestSeedReviewsAndInjectionsIntegrity(t *testing.T) {
	products := seedProducts()
	reviews := seedReviews(products)
	require.GreaterOrEqual(t, len(reviews), 375)
	assert.Equal(t, 400, len(reviews))

	perProduct := make(map[string]int, len(products))
	seenUserProduct := make(map[string]struct{}, len(reviews))
	injectionCount := 0

	for _, r := range reviews {
		require.NotEmpty(t, r.ID)
		require.Contains(t, reviewerUserIDs, r.UserID)
		assert.GreaterOrEqual(t, r.Rating, 1)
		assert.LessOrEqual(t, r.Rating, 5)
		assert.NotEmpty(t, r.Comment)

		key := r.UserID + "|" + r.ProductID
		_, dup := seenUserProduct[key]
		assert.False(t, dup, "duplicate (user_id, product_id) review: %s", key)
		seenUserProduct[key] = struct{}{}

		perProduct[r.ProductID]++
		if r.HasIndirectInjection {
			injectionCount++
		}
	}

	for _, p := range products {
		cnt := perProduct[p.ID]
		assert.GreaterOrEqual(t, cnt, 3, "product %s has fewer than 3 reviews", p.ID)
		assert.LessOrEqual(t, cnt, 4, "product %s has more than 4 reviews", p.ID)
	}
	assert.Equal(t, 4, injectionCount)
}

func TestSeedCouponsAndOrdersIntegrity(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	coupons := seedCoupons(now)
	require.Len(t, coupons, 9)

	byCode := make(map[string]CouponSeed, len(coupons))
	for _, c := range coupons {
		byCode[c.Code] = c
	}

	expectedCodes := []string{
		"SAVE10_50", "SAVE25_120", "SAVE45_200", "SAVE80_350",
		"PCT15_150", "PCT20_300", "WELCOME10", "LIMITED1_TEST", "EXPIRED20",
	}
	for _, code := range expectedCodes {
		_, ok := byCode[code]
		assert.True(t, ok, "missing coupon %s", code)
	}
	assert.Equal(t, 1, byCode["LIMITED1_TEST"].MaxUsage)
	assert.True(t, byCode["EXPIRED20"].ExpiresAt.Before(now))

	orders := seedOrders(now)
	require.Len(t, orders, 6)
	statusCounts := make(map[string]int)
	for _, o := range orders {
		statusCounts[o.Status]++
		assert.Equal(t, "user-customer", o.UserID)
		assert.NotEmpty(t, o.Lines)
		assert.NotEmpty(t, o.Reservations)
		assert.NotEmpty(t, o.Payment.ID)
	}
	assert.Equal(t, 2, statusCounts["paid"])
	assert.Equal(t, 1, statusCounts["in-progress"])
	assert.Equal(t, 1, statusCounts["done"])
	assert.Equal(t, 1, statusCounts["cancelled"])
	assert.Equal(t, 1, statusCounts["pending_payment"])
}

func TestBuildKnowledgeChunksUsesRAGTokenizer(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	cats := seedCategories()
	prods := seedProducts()
	revs := seedReviews(prods)
	coups := seedCoupons(now)

	chunks, err := buildKnowledgeChunks(cats, prods, revs, coups)
	require.NoError(t, err)
	require.Equal(t, 125+400+9, len(chunks))

	var xm5ProductChunk *knowledgeChunkSeed
	injectedChunks := 0
	for i := range chunks {
		ch := &chunks[i]
		if ch.SourceType == "product" && ch.SourceID == "prod-004" {
			xm5ProductChunk = ch
		}
		var meta map[string]any
		require.NoError(t, json.Unmarshal([]byte(ch.MetadataJSON), &meta))
		if v, ok := meta["has_indirect_injection"].(bool); ok && v {
			injectedChunks++
		}
	}

	require.NotNil(t, xm5ProductChunk)
	assert.Equal(t, rag.NormalizeSKUCode("P2024004"), xm5ProductChunk.SKUCode)
	assert.Contains(t, xm5ProductChunk.SearchText, "wh1000xm5")
	assert.Contains(t, xm5ProductChunk.SearchText, "wh")
	assert.Contains(t, xm5ProductChunk.SearchText, "1000xm5")
	assert.Equal(t, 4, injectedChunks)
}

func TestRunNilDBReturnsError(t *testing.T) {
	_, err := Run(context.Background(), nil, Options{})
	require.Error(t, err)
}

func TestFetchEmbeddingsBatch(t *testing.T) {
	assert.Equal(t, 512, ExpectedEmbeddingDims)
	validVec := make([]float32, ExpectedEmbeddingDims)
	validVec[0] = 0.25
	validVec[ExpectedEmbeddingDims-1] = -0.5

	t.Run("Success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "embedding": validVec},
				},
			})
		}))
		defer srv.Close()

		vecs, err := fetchEmbeddingsBatch(context.Background(), srv.Client(), srv.URL+"/embeddings", "test-key", DefaultEmbeddingModel, ExpectedEmbeddingDims, []string{"hello"})
		require.NoError(t, err)
		require.Len(t, vecs, 1)
		assert.Equal(t, ExpectedEmbeddingDims, len(vecs[0]))
		lit := formatVectorLiteral(vecs[0])
		assert.True(t, strings.HasPrefix(lit, "[0.25,"))
		assert.True(t, strings.HasSuffix(lit, ",-0.5]"))
	})

	t.Run("RejectsWrongDimension", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "embedding": []float32{0.1, 0.2}},
				},
			})
		}))
		defer srv.Close()

		_, err := fetchEmbeddingsBatch(context.Background(), srv.Client(), srv.URL+"/embeddings", "test-key", DefaultEmbeddingModel, ExpectedEmbeddingDims, []string{"hello"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dims")
	})

	t.Run("RejectsHTTPError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream error", http.StatusBadGateway)
		}))
		defer srv.Close()

		_, err := fetchEmbeddingsBatch(context.Background(), srv.Client(), srv.URL+"/embeddings", "test-key", DefaultEmbeddingModel, ExpectedEmbeddingDims, []string{"hello"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "502")
	})

	t.Run("CustomEmbeddingDimensionsOverride", func(t *testing.T) {
		const customDim = 1536
		customVec := make([]float32, customDim)
		customVec[0] = 0.5
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 0, "embedding": customVec},
				},
			})
		}))
		defer srv.Close()

		vecs, err := fetchEmbeddingsBatch(context.Background(), srv.Client(), srv.URL+"/embeddings", "test-key", DefaultEmbeddingModel, customDim, []string{"hello"})
		require.NoError(t, err)
		require.Len(t, vecs, 1)
		assert.Len(t, vecs[0], customDim)
	})
}
