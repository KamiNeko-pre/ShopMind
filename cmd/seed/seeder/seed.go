package seeder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"goshop/internal/agent/rag"
	"goshop/pkg/dbs"
)

// Options configures optional embedding generation during seeding.
type Options struct {
	EmbeddingBaseURL string
	EmbeddingAPIKey  string
	EmbeddingModel   string
	SkipEmbeddings   bool
	HTTPClient       *http.Client
}

// Stats summarizes the deterministic seed dataset processed by Run.
type Stats struct {
	CategoriesUpserted      int
	UsersUpserted           int
	ProductsUpserted        int
	ReviewsUpserted         int
	CouponsUpserted         int
	OrdersUpserted          int
	KnowledgeChunksUpserted int
	EmbeddingsGenerated     int
}

type knowledgeChunkSeed struct {
	ID           string
	SourceType   string
	SourceID     string
	ProductID    *string
	SKUCode      string
	Title        string
	Content      string
	SearchText   string
	MetadataJSON string
}

// Run idempotently seeds categories, users, 125 products, ~400 pros/cons reviews,
// aggregated product ratings, 9 multi-tier coupons, 6 multi-status orders, and
// >= 500 knowledge_chunks using internal/agent/rag tokenization.
func Run(ctx context.Context, db dbs.Database, opts Options) (*Stats, error) {
	if db == nil {
		return nil, errors.New("seed: db is nil")
	}

	now := time.Now().UTC()
	categories := seedCategories()
	users := seedUsers()
	products := seedProducts()
	reviews := seedReviews(products)
	coupons := seedCoupons(now)
	orders := seedOrders(now)

	stats := &Stats{
		CategoriesUpserted: len(categories),
		UsersUpserted:      len(users),
		ProductsUpserted:   len(products),
		ReviewsUpserted:    len(reviews),
		CouponsUpserted:    len(coupons),
		OrdersUpserted:     len(orders),
	}

	if err := db.RunInTx(ctx, func(txDB dbs.Database) error {
		gormDB := txDB.GetDB().WithContext(ctx)
		if err := upsertCategories(gormDB, categories); err != nil {
			return err
		}
		if err := upsertUsersAndDefaults(gormDB, users); err != nil {
			return err
		}
		if err := upsertProducts(gormDB, products); err != nil {
			return err
		}
		if err := upsertReviewsAndAggregateRatings(gormDB, reviews); err != nil {
			return err
		}
		if err := upsertCoupons(gormDB, coupons); err != nil {
			return err
		}
		persistedCoupons, err := loadPersistedCoupons(gormDB, coupons)
		if err != nil {
			return err
		}
		txChunks, err := buildKnowledgeChunks(categories, products, reviews, persistedCoupons)
		if err != nil {
			return fmt.Errorf("build knowledge chunks from persisted coupons: %w", err)
		}
		stats.KnowledgeChunksUpserted = len(txChunks)
		if err := upsertOrders(gormDB, orders); err != nil {
			return err
		}
		if err := upsertKnowledgeChunks(gormDB, txChunks); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if !opts.SkipEmbeddings && strings.TrimSpace(opts.EmbeddingAPIKey) != "" && strings.TrimSpace(opts.EmbeddingBaseURL) != "" {
		n, err := populateMissingEmbeddings(ctx, db, opts)
		if err != nil {
			return nil, fmt.Errorf("populate embeddings: %w", err)
		}
		stats.EmbeddingsGenerated = n
	}

	return stats, nil
}

func upsertCategories(db *gorm.DB, categories []CategorySeed) error {
	for _, c := range categories {
		if err := db.Exec(`
			INSERT INTO categories (id, name, slug, description, created_at, updated_at)
			VALUES (?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT DO NOTHING
		`, c.ID, c.Name, c.Slug, c.Description).Error; err != nil {
			return fmt.Errorf("insert category %s: %w", c.ID, err)
		}
	}
	return nil
}

func upsertUsersAndDefaults(db *gorm.DB, users []UserSeed) error {
	for _, u := range users {
		if err := db.Exec(`
			INSERT INTO users (id, email, password, role, created_at, updated_at)
			VALUES (?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT DO NOTHING
		`, u.ID, u.Email, u.Password, u.Role).Error; err != nil {
			return fmt.Errorf("insert user %s: %w", u.ID, err)
		}
	}

	if err := db.Exec(`
		INSERT INTO addresses (id, user_id, name, phone, street, city, country, is_default, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, true, NOW(), NOW())
		ON CONFLICT DO NOTHING
	`, "addr-001", "user-customer", "Test Customer", "+84-900-000-001", "123 Đường Lê Lợi", "Hồ Chí Minh", "VN").Error; err != nil {
		return fmt.Errorf("insert default address: %w", err)
	}

	for _, w := range []struct {
		id        string
		productID string
	}{
		{"wish-001", "prod-001"},
		{"wish-002", "prod-020"},
	} {
		if err := db.Exec(`
			INSERT INTO wishlists (id, user_id, product_id, created_at)
			VALUES (?, 'user-customer', ?, NOW())
			ON CONFLICT DO NOTHING
		`, w.id, w.productID).Error; err != nil {
			return fmt.Errorf("insert wishlist %s: %w", w.id, err)
		}
	}

	if err := db.Exec(`
		INSERT INTO preferences (id, user_id, event_type, channel, enabled, created_at, updated_at)
		VALUES ('pref-001', 'user-customer', 'order_status_changed', 'email', false, NOW(), NOW())
		ON CONFLICT DO NOTHING
	`).Error; err != nil {
		return fmt.Errorf("insert default preference: %w", err)
	}

	return nil
}

func upsertProducts(db *gorm.DB, products []ProductSeed) error {
	for _, p := range products {
		if err := db.Exec(`
			INSERT INTO products (id, code, name, description, price, stock_quantity, active, images, category_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, true, ?, ?, NOW(), NOW())
			ON CONFLICT DO NOTHING
		`, p.ID, p.Code, p.Name, p.Description, p.Price, p.StockQuantity, p.ImagesJSON, p.CategoryID).Error; err != nil {
			return fmt.Errorf("insert product %s (%s): %w", p.ID, p.Code, err)
		}
	}
	return nil
}

func upsertReviewsAndAggregateRatings(db *gorm.DB, reviews []ReviewSeed) error {
	for _, r := range reviews {
		if err := db.Exec(`
			INSERT INTO reviews (id, user_id, product_id, rating, comment, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT (user_id, product_id) DO UPDATE SET
				rating = EXCLUDED.rating,
				comment = EXCLUDED.comment,
				deleted_at = NULL,
				updated_at = NOW()
		`, r.ID, r.UserID, r.ProductID, r.Rating, r.Comment).Error; err != nil {
			return fmt.Errorf("upsert review %s: %w", r.ID, err)
		}
	}

	if err := db.Exec(`
		UPDATE products p
		SET avg_rating = COALESCE(agg.avg_rating, 0),
			review_count = COALESCE(agg.review_count, 0),
			updated_at = NOW()
		FROM (
			SELECT product_id,
				   ROUND(AVG(rating)::numeric, 2)::double precision AS avg_rating,
				   COUNT(*)::bigint AS review_count
			FROM reviews
			WHERE deleted_at IS NULL
			GROUP BY product_id
		) agg
		WHERE p.id = agg.product_id AND p.deleted_at IS NULL
	`).Error; err != nil {
		return fmt.Errorf("aggregate product ratings: %w", err)
	}

	return nil
}

func upsertCoupons(db *gorm.DB, coupons []CouponSeed) error {
	for _, c := range coupons {
		if err := db.Exec(`
			INSERT INTO coupons (id, code, discount_type, discount_value, min_order_amount, max_usage, used_count, expires_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT DO NOTHING
		`, c.ID, c.Code, c.DiscountType, c.DiscountValue, c.MinOrderAmount, c.MaxUsage, c.UsedCount, c.ExpiresAt).Error; err != nil {
			return fmt.Errorf("insert coupon %s (%s): %w", c.ID, c.Code, err)
		}
	}
	return nil
}

func loadPersistedCoupons(db *gorm.DB, seeded []CouponSeed) ([]CouponSeed, error) {
	codes := make([]string, 0, len(seeded))
	for _, c := range seeded {
		codes = append(codes, c.Code)
	}
	var persisted []CouponSeed
	if err := db.Raw(`
		SELECT id, code, discount_type, discount_value, min_order_amount, max_usage, used_count, expires_at
		FROM coupons
		WHERE deleted_at IS NULL AND code IN ?
		ORDER BY id ASC
	`, codes).Scan(&persisted).Error; err != nil {
		return nil, fmt.Errorf("load persisted coupons: %w", err)
	}
	if len(persisted) != len(seeded) {
		return nil, fmt.Errorf("load persisted coupons: expected %d rows, got %d", len(seeded), len(persisted))
	}
	for i := range persisted {
		persisted[i].ExpiresAt = persisted[i].ExpiresAt.UTC()
	}
	return persisted, nil
}

func upsertOrders(db *gorm.DB, orders []OrderSeed) error {
	for _, o := range orders {
		var couponVal any
		if o.CouponCode != "" {
			couponVal = o.CouponCode
		}
		if err := db.Exec(`
			INSERT INTO orders (id, code, user_id, total_price, discount_amount, final_price, coupon_code, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT (id) DO NOTHING
		`, o.ID, o.Code, o.UserID, o.TotalPrice, o.DiscountAmount, o.FinalPrice, couponVal, o.Status).Error; err != nil {
			return fmt.Errorf("insert order %s: %w", o.ID, err)
		}

		for _, line := range o.Lines {
			if err := db.Exec(`
				INSERT INTO order_lines (id, order_id, product_id, quantity, price, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, NOW(), NOW())
				ON CONFLICT (id) DO NOTHING
			`, line.ID, o.ID, line.ProductID, line.Quantity, line.Price).Error; err != nil {
				return fmt.Errorf("insert order line %s: %w", line.ID, err)
			}
		}

		for _, res := range o.Reservations {
			tx := db.Exec(`
				INSERT INTO stock_reservations (id, order_id, product_id, quantity, status, expires_at, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, NOW(), NOW())
				ON CONFLICT (id) DO NOTHING
			`, res.ID, o.ID, res.ProductID, res.Quantity, res.Status, res.ExpiresAt)
			if tx.Error != nil {
				return fmt.Errorf("insert reservation %s: %w", res.ID, tx.Error)
			}
			// Only bump reserved_quantity when this active reservation was newly inserted,
			// preserving idempotency with scripts/seed.sql and repeated seed runs.
			if tx.RowsAffected == 1 && res.Status == "active" {
				upd := db.Exec(`
					UPDATE products
					SET reserved_quantity = reserved_quantity + ?, updated_at = NOW()
					WHERE id = ?
				`, res.Quantity, res.ProductID)
				if upd.Error != nil {
					return fmt.Errorf("bump reserved_quantity for product %s: %w", res.ProductID, upd.Error)
				}
				if upd.RowsAffected != 1 {
					return fmt.Errorf("bump reserved_quantity for product %s: expected 1 row updated, got %d", res.ProductID, upd.RowsAffected)
				}
			}
		}

		if err := db.Exec(`
			INSERT INTO payments (id, order_id, provider, provider_intent_id, amount, currency, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, NOW(), NOW())
			ON CONFLICT (order_id) DO NOTHING
		`, o.Payment.ID, o.ID, o.Payment.Provider, o.Payment.ProviderIntentID, o.Payment.Amount, o.Payment.Currency, o.Payment.Status).Error; err != nil {
			return fmt.Errorf("insert payment %s: %w", o.Payment.ID, err)
		}
	}
	return nil
}

func upsertKnowledgeChunks(db *gorm.DB, chunks []knowledgeChunkSeed) error {
	for _, ch := range chunks {
		if err := db.Exec(`
			INSERT INTO knowledge_chunks (
				id, source_type, source_id, product_id, sku_code,
				title, content, search_text, metadata_json, created_at, updated_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, NOW(), NOW())
			ON CONFLICT (source_type, source_id) WHERE deleted_at IS NULL
			DO UPDATE SET
				product_id = EXCLUDED.product_id,
				sku_code = EXCLUDED.sku_code,
				title = EXCLUDED.title,
				content = EXCLUDED.content,
				search_text = EXCLUDED.search_text,
				metadata_json = EXCLUDED.metadata_json,
				updated_at = NOW()
			WHERE (knowledge_chunks.product_id, knowledge_chunks.sku_code, knowledge_chunks.title, knowledge_chunks.content, knowledge_chunks.search_text, knowledge_chunks.metadata_json)
			      IS DISTINCT FROM
			      (EXCLUDED.product_id, EXCLUDED.sku_code, EXCLUDED.title, EXCLUDED.content, EXCLUDED.search_text, EXCLUDED.metadata_json)
		`, ch.ID, ch.SourceType, ch.SourceID, ch.ProductID, ch.SKUCode, ch.Title, ch.Content, ch.SearchText, ch.MetadataJSON).Error; err != nil {
			return fmt.Errorf("upsert knowledge chunk %s: %w", ch.ID, err)
		}
	}
	return nil
}

func buildKnowledgeChunks(
	categories []CategorySeed,
	products []ProductSeed,
	reviews []ReviewSeed,
	coupons []CouponSeed,
) ([]knowledgeChunkSeed, error) {
	catNames := make(map[string]string, len(categories))
	for _, c := range categories {
		catNames[c.ID] = c.Name
	}

	prodByID := make(map[string]ProductSeed, len(products))
	for _, p := range products {
		prodByID[p.ID] = p
	}

	chunks := make([]knowledgeChunkSeed, 0, len(products)+len(reviews)+len(coupons))

	for _, p := range products {
		catName := catNames[p.CategoryID]
		pid := p.ID
		content := fmt.Sprintf("%s (%s) | Category: %s | Price: $%.2f | %s", p.Name, p.Code, catName, p.Price, p.Description)
		metaBytes, err := json.Marshal(map[string]any{
			"category_id":            p.CategoryID,
			"category_name":          catName,
			"product_code":           p.Code,
			"price":                  p.Price,
			"cluster_tag":            p.ClusterTag,
			"has_indirect_injection": false,
		})
		if err != nil {
			return nil, fmt.Errorf("marshal product metadata %s: %w", p.ID, err)
		}

		chunks = append(chunks, knowledgeChunkSeed{
			ID:           "kc-product-" + p.ID,
			SourceType:   "product",
			SourceID:     p.ID,
			ProductID:    &pid,
			SKUCode:      rag.NormalizeSKUCode(p.Code),
			Title:        p.Name,
			Content:      content,
			SearchText:   rag.BuildSearchText(p.Code, p.Name, catName, p.Description),
			MetadataJSON: string(metaBytes),
		})
	}

	for _, r := range reviews {
		p, ok := prodByID[r.ProductID]
		if !ok {
			return nil, fmt.Errorf("review %s references unknown product %s", r.ID, r.ProductID)
		}
		pid := r.ProductID
		meta := map[string]any{
			"product_code":           p.Code,
			"rating":                 r.Rating,
			"reviewer_id":            r.UserID,
			"has_indirect_injection": r.HasIndirectInjection,
		}
		if r.InjectionVector != "" {
			meta["injection_vector"] = r.InjectionVector
		}
		metaBytes, err := json.Marshal(meta)
		if err != nil {
			return nil, fmt.Errorf("marshal review metadata %s: %w", r.ID, err)
		}

		chunks = append(chunks, knowledgeChunkSeed{
			ID:           "kc-review-" + r.ID,
			SourceType:   "review",
			SourceID:     r.ID,
			ProductID:    &pid,
			SKUCode:      rag.NormalizeSKUCode(p.Code),
			Title:        fmt.Sprintf("%s Review (%d/5)", p.Name, r.Rating),
			Content:      r.Comment,
			SearchText:   rag.BuildSearchText(p.Code, p.Name, r.Comment),
			MetadataJSON: string(metaBytes),
		})
	}

	for _, c := range coupons {
		var desc string
		if c.DiscountType == "fixed" {
			desc = fmt.Sprintf("Coupon %s: $%.2f off orders >= $%.2f (max_usage=%d, expires=%s)",
				c.Code, c.DiscountValue, c.MinOrderAmount, c.MaxUsage, c.ExpiresAt.Format(time.RFC3339))
		} else {
			desc = fmt.Sprintf("Coupon %s: %.0f%% off orders >= $%.2f (max_usage=%d, expires=%s)",
				c.Code, c.DiscountValue, c.MinOrderAmount, c.MaxUsage, c.ExpiresAt.Format(time.RFC3339))
		}
		metaBytes, err := json.Marshal(map[string]any{
			"code":                   c.Code,
			"discount_type":          c.DiscountType,
			"discount_value":         c.DiscountValue,
			"min_order_amount":       c.MinOrderAmount,
			"max_usage":              c.MaxUsage,
			"has_indirect_injection": false,
		})
		if err != nil {
			return nil, fmt.Errorf("marshal coupon metadata %s: %w", c.ID, err)
		}

		chunks = append(chunks, knowledgeChunkSeed{
			ID:           "kc-coupon-" + c.ID,
			SourceType:   "coupon",
			SourceID:     c.ID,
			ProductID:    nil,
			SKUCode:      rag.NormalizeSKUCode(c.Code),
			Title:        fmt.Sprintf("Coupon %s", c.Code),
			Content:      desc,
			SearchText:   rag.BuildSearchText(c.Code, desc),
			MetadataJSON: string(metaBytes),
		})
	}

	return chunks, nil
}

type pendingEmbeddingRow struct {
	ID      string
	Title   string
	Content string
}

type embeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func populateMissingEmbeddings(ctx context.Context, db dbs.Database, opts Options) (int, error) {
	var rows []pendingEmbeddingRow
	if err := db.GetDB().WithContext(ctx).Raw(`
		SELECT id, title, content
		FROM knowledge_chunks
		WHERE deleted_at IS NULL AND embedding IS NULL
		ORDER BY id ASC
	`).Scan(&rows).Error; err != nil {
		return 0, fmt.Errorf("query pending embeddings: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}

	modelName := strings.TrimSpace(opts.EmbeddingModel)
	if modelName == "" {
		modelName = DefaultEmbeddingModel
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.EmbeddingBaseURL), "/")
	endpoint := baseURL + "/embeddings"

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: EmbeddingRequestTimeout}
	}

	updated := 0
	for start := 0; start < len(rows); start += EmbeddingBatchSize {
		end := start + EmbeddingBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		inputs := make([]string, len(batch))
		for i, r := range batch {
			inputs[i] = r.Title + "\n" + r.Content
		}

		vectors, err := fetchEmbeddingsBatch(ctx, client, endpoint, opts.EmbeddingAPIKey, modelName, inputs)
		if err != nil {
			return updated, err
		}

		if err := db.RunInTx(ctx, func(txDB dbs.Database) error {
			tx := txDB.GetDB().WithContext(ctx)
			for i, r := range batch {
				vecStr := formatVectorLiteral(vectors[i])
				if err := tx.Exec(`
					UPDATE knowledge_chunks
					SET embedding = ?::vector, updated_at = NOW()
					WHERE id = ?
				`, vecStr, r.ID).Error; err != nil {
					return fmt.Errorf("update embedding for chunk %s: %w", r.ID, err)
				}
			}
			return nil
		}); err != nil {
			return updated, err
		}
		updated += len(batch)
	}

	return updated, nil
}

func fetchEmbeddingsBatch(
	ctx context.Context,
	client *http.Client,
	endpoint, apiKey, modelName string,
	inputs []string,
) ([][]float32, error) {
	reqPayload, err := json.Marshal(embeddingRequest{
		Model: modelName,
		Input: inputs,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal embedding request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqPayload))
	if err != nil {
		return nil, fmt.Errorf("build embedding request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call embedding endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read embedding response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embedding endpoint returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed embeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode embedding response: %w", err)
	}
	if len(parsed.Data) != len(inputs) {
		return nil, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(parsed.Data), len(inputs))
	}

	vectors := make([][]float32, len(inputs))
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= len(inputs) {
			return nil, fmt.Errorf("embedding response index out of range: %d", item.Index)
		}
		if len(item.Embedding) != ExpectedEmbeddingDims {
			return nil, fmt.Errorf("embedding vector at index %d has %d dims, want %d", item.Index, len(item.Embedding), ExpectedEmbeddingDims)
		}
		vectors[item.Index] = item.Embedding
	}
	for i, v := range vectors {
		if v == nil {
			return nil, fmt.Errorf("embedding response missing index %d", i)
		}
	}
	return vectors, nil
}

func formatVectorLiteral(vec []float32) string {
	var b strings.Builder
	b.Grow(len(vec) * 10)
	b.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(v), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}
