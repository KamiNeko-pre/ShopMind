package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"goshop/internal/agent/rag"
	"goshop/internal/agent/solver"
	orderModel "goshop/internal/order/model"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
)

const (
	ToolSearchCatalogAndReviews       = "search_catalog_and_reviews"
	ToolComputeOptimalBundleAndCoupon = "compute_optimal_bundle_and_coupons"
	ToolGetOrderDetail                = "get_order_detail"
	ToolFetchExternalPrice            = "fetch_external_price_via_gorelay"
)

// CatalogRetriever abstracts rag.Retriever for testability and decoupling.
type CatalogRetriever interface {
	HybridSearch(ctx context.Context, query string, opts rag.SearchOptions) ([]rag.ChunkHit, rag.SearchMetrics, error)
}

// BundleSolver abstracts solver.Solver for testability and decoupling.
type BundleSolver interface {
	SolveOptimalBundle(ctx context.Context, input solver.BundleInput) (*solver.BundleSolution, error)
}

// OrderReader abstracts order ownership verification and detail retrieval.
type OrderReader interface {
	GetOrderForActor(ctx context.Context, orderID, actorID, actorRole string) (*orderModel.Order, error)
}

// PGCatalogReader implements solver.CatalogReader against the PostgreSQL products table.
type PGCatalogReader struct {
	db dbs.Database
}

// NewPGCatalogReader constructs a read-only PostgreSQL CatalogReader.
func NewPGCatalogReader(db dbs.Database) *PGCatalogReader {
	return &PGCatalogReader{db: db}
}

type pgCatalogRow struct {
	ID               string  `gorm:"column:id"`
	Code             string  `gorm:"column:code"`
	Name             string  `gorm:"column:name"`
	Description      string  `gorm:"column:description"`
	CategoryID       string  `gorm:"column:category_id"`
	Price            float64 `gorm:"column:price"`
	Active           bool    `gorm:"column:active"`
	StockQuantity    int     `gorm:"column:stock_quantity"`
	ReservedQuantity int     `gorm:"column:reserved_quantity"`
	AvgRating        float64 `gorm:"column:avg_rating"`
	ReviewCount      int     `gorm:"column:review_count"`
	ReviewSummary    string  `gorm:"column:review_summary"`
}

func (r pgCatalogRow) toCatalogProduct() solver.CatalogProduct {
	return solver.CatalogProduct{
		ID:               r.ID,
		Code:             r.Code,
		Name:             r.Name,
		Description:      r.Description,
		CategoryID:       r.CategoryID,
		Price:            r.Price,
		Active:           r.Active,
		StockQuantity:    r.StockQuantity,
		ReservedQuantity: r.ReservedQuantity,
		AvgRating:        r.AvgRating,
		ReviewCount:      r.ReviewCount,
		ReviewSummary:    r.ReviewSummary,
	}
}

const pgCatalogSelectCols = `
		SELECT p.id, p.code, p.name, COALESCE(p.description, '') AS description,
		       COALESCE(p.category_id, '') AS category_id,
		       p.price, p.active, p.stock_quantity, p.reserved_quantity, p.avg_rating, p.review_count,
		       COALESCE((SELECT string_agg(r.comment, ' ' ORDER BY r.id ASC) FROM reviews r WHERE r.product_id = p.id AND r.deleted_at IS NULL), '') AS review_summary
		FROM products p`

// ListProductsByCategory returns all non-deleted products matching categoryID, category slug, or category name ordered deterministically.
func (r *PGCatalogReader) ListProductsByCategory(ctx context.Context, categoryID string) ([]solver.CatalogProduct, error) {
	if r == nil || r.db == nil || r.db.GetDB() == nil {
		return nil, errors.New("catalog reader: database is nil")
	}
	trimmed := strings.TrimSpace(categoryID)
	var rows []pgCatalogRow
	if err := r.db.GetDB().WithContext(ctx).Raw(pgCatalogSelectCols+`
		LEFT JOIN categories c ON c.id = p.category_id AND c.deleted_at IS NULL
		WHERE p.deleted_at IS NULL
		  AND (p.category_id = ? OR LOWER(COALESCE(c.slug, '')) = LOWER(?) OR LOWER(COALESCE(c.name, '')) = LOWER(?))
		ORDER BY p.id ASC
	`, trimmed, trimmed, trimmed).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]solver.CatalogProduct, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toCatalogProduct())
	}
	return out, nil
}

// GetProductByID returns a single non-deleted product by ID or SKU code, or apperror.ErrNotFound if absent.
func (r *PGCatalogReader) GetProductByID(ctx context.Context, productID string) (*solver.CatalogProduct, error) {
	if r == nil || r.db == nil || r.db.GetDB() == nil {
		return nil, errors.New("catalog reader: database is nil")
	}
	trimmed := strings.TrimSpace(productID)
	var rows []pgCatalogRow
	if err := r.db.GetDB().WithContext(ctx).Raw(pgCatalogSelectCols+`
		WHERE p.deleted_at IS NULL AND (p.id = ? OR LOWER(p.code) = LOWER(?))
		LIMIT 1
	`, trimmed, trimmed).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, apperror.WrapMessage(apperror.ErrNotFound, nil, fmt.Sprintf("product %s not found", productID))
	}
	p := rows[0].toCatalogProduct()
	return &p, nil
}

// SearchCatalogAndReviewsTool queries hybrid RAG (products, reviews, coupons) and wraps
// returned text inside <untrusted_catalog_data>...</untrusted_catalog_data>.
type SearchCatalogAndReviewsTool struct {
	retriever CatalogRetriever
}

// NewSearchCatalogAndReviewsTool constructs the search_catalog_and_reviews read-only tool.
func NewSearchCatalogAndReviewsTool(retriever CatalogRetriever) *SearchCatalogAndReviewsTool {
	return &SearchCatalogAndReviewsTool{retriever: retriever}
}

func (t *SearchCatalogAndReviewsTool) Name() string { return ToolSearchCatalogAndReviews }
func (t *SearchCatalogAndReviewsTool) Description() string {
	return "Search the product catalog, customer reviews (pros/cons), and active coupon rules using hybrid semantic and keyword retrieval."
}
func (t *SearchCatalogAndReviewsTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *SearchCatalogAndReviewsTool) IsReadOnly() bool       { return true }
func (t *SearchCatalogAndReviewsTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"query"},
		"properties": map[string]any{
			"query": map[string]any{
				"type":      "string",
				"minLength": 1,
			},
			"mode": map[string]any{
				"type": "string",
				"enum": []string{string(rag.ModeHybrid), string(rag.ModeVector), string(rag.ModeFTS)},
			},
			"source_types": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "string",
					"enum": []string{rag.SourceTypeProduct, rag.SourceTypeReview, rag.SourceTypeCoupon},
				},
			},
			"top_k": map[string]any{
				"type":    "integer",
				"minimum": 1,
				"maximum": 20,
			},
		},
	}
}

type searchCatalogArgs struct {
	Query       string   `json:"query"`
	Mode        string   `json:"mode,omitempty"`
	SourceTypes []string `json:"source_types,omitempty"`
	TopK        int      `json:"top_k,omitempty"`
}

func (t *SearchCatalogAndReviewsTool) Execute(ctx context.Context, _ ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.retriever == nil {
		return nil, errors.New("search_catalog_and_reviews: retriever is not configured")
	}
	var args searchCatalogArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode search args: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, errors.New("query must not be empty")
	}

	mode := rag.SearchMode(strings.TrimSpace(args.Mode))
	if mode == "" {
		mode = rag.ModeHybrid
	}
	hits, metrics, err := t.retriever.HybridSearch(ctx, query, rag.SearchOptions{
		Mode:        mode,
		SourceTypes: args.SourceTypes,
		FinalTopK:   args.TopK,
	})
	if err != nil {
		return nil, err
	}

	payload, err := json.Marshal(map[string]any{
		"hits":    hits,
		"metrics": metrics,
	})
	if err != nil {
		return nil, err
	}

	wrapped := wrapUntrustedXML("untrusted_catalog_data", string(payload))
	return &ToolResult{
		Content:   wrapped,
		Untrusted: true,
		Metadata: map[string]any{
			"hit_count": len(hits),
			"metrics":   metrics,
		},
	}, nil
}

// ComputeOptimalBundleTool runs deterministic bundle + coupon optimization using
// tctx.ActorUserID (never trusting LLM-supplied user IDs).
type ComputeOptimalBundleTool struct {
	solver BundleSolver
}

// NewComputeOptimalBundleTool constructs the compute_optimal_bundle_and_coupons read-only tool.
func NewComputeOptimalBundleTool(s BundleSolver) *ComputeOptimalBundleTool {
	return &ComputeOptimalBundleTool{solver: s}
}

func (t *ComputeOptimalBundleTool) Name() string { return ToolComputeOptimalBundleAndCoupon }
func (t *ComputeOptimalBundleTool) Description() string {
	return "Deterministically compute the optimal in-stock product bundle and best applicable coupon across full categories within budget, min_rating, and avoid_keywords (review/catalog) constraints. Pass category_id (category ID, slug such as electronics/clothing/home-kitchen/sports-outdoors/books/beauty-health, or category name) directly for each slot—do NOT pre-filter categories via RAG into candidate_product_ids unless the user explicitly requires a specific product. Pass returned lines, coupon_code, budget, min_rating, and avoid_keywords verbatim to propose_place_order."
}
func (t *ComputeOptimalBundleTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *ComputeOptimalBundleTool) IsReadOnly() bool       { return true }
func (t *ComputeOptimalBundleTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"budget", "slots"},
		"properties": map[string]any{
			"budget": map[string]any{
				"type":             "number",
				"exclusiveMinimum": 0,
			},
			"slots": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": solver.DefaultMaxBundleLines,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"slot_name"},
					"properties": map[string]any{
						"slot_name": map[string]any{
							"type":      "string",
							"minLength": 1,
						},
						"category_id": map[string]any{"type": "string"},
						"candidate_product_ids": map[string]any{
							"type":  "array",
							"items": map[string]any{"type": "string", "minLength": 1},
						},
						"quantity": map[string]any{
							"type":    "integer",
							"minimum": 1,
						},
						"optional": map[string]any{"type": "boolean"},
						"max_unit_price": map[string]any{
							"type":    "number",
							"minimum": 0,
						},
					},
				},
			},
			"min_rating": map[string]any{
				"type":    "number",
				"minimum": 0,
				"maximum": 5,
			},
			"avoid_keywords": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			"excluded_product_ids": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			"optimize_mode": map[string]any{
				"type": "string",
				"enum": []string{string(solver.OptimizeBestValue), string(solver.OptimizeLowestPrice)},
			},
			"max_lines": map[string]any{
				"type":    "integer",
				"minimum": 1,
				"maximum": solver.DefaultMaxBundleLines,
			},
		},
	}
}

type computeBundleArgs struct {
	UserID             string              `json:"user_id,omitempty"` // ignored; always overridden by tctx.ActorUserID
	Budget             float64             `json:"budget"`
	Slots              []solver.BundleSlot `json:"slots"`
	MinRating          float64             `json:"min_rating,omitempty"`
	AvoidKeywords      []string            `json:"avoid_keywords,omitempty"`
	ExcludedProductIDs []string            `json:"excluded_product_ids,omitempty"`
	OptimizeMode       solver.OptimizeMode `json:"optimize_mode,omitempty"`
	MaxLines           int                 `json:"max_lines,omitempty"`
}

func (t *ComputeOptimalBundleTool) Execute(ctx context.Context, tctx ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.solver == nil {
		return nil, errors.New("compute_optimal_bundle_and_coupons: solver is not configured")
	}
	if strings.TrimSpace(tctx.ActorUserID) == "" {
		return nil, apperror.ErrUnauthorized
	}
	var args computeBundleArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode bundle args: %w", err)
	}

	sol, err := t.solver.SolveOptimalBundle(ctx, solver.BundleInput{
		UserID:             tctx.ActorUserID,
		Slots:              args.Slots,
		Budget:             args.Budget,
		MinRating:          args.MinRating,
		AvoidKeywords:      args.AvoidKeywords,
		ExcludedProductIDs: args.ExcludedProductIDs,
		OptimizeMode:       args.OptimizeMode,
		MaxLines:           args.MaxLines,
	})
	if err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(sol)
	if err != nil {
		return nil, err
	}
	return &ToolResult{
		Content:   string(encoded),
		Untrusted: false,
		Metadata: map[string]any{
			"coupon_code":     sol.CouponCode,
			"total_price":     sol.TotalPrice,
			"discount_amount": sol.DiscountAmount,
			"final_price":     sol.FinalPrice,
			"free_shipping":   sol.FreeShipping,
			"alternatives":    len(sol.CandidateAlternatives),
		},
	}, nil
}

// GetOrderDetailTool reads a customer's own order via orderSvc.GetOrderForActor.
type GetOrderDetailTool struct {
	orders OrderReader
}

// NewGetOrderDetailTool constructs the get_order_detail read-only tool.
func NewGetOrderDetailTool(orders OrderReader) *GetOrderDetailTool {
	return &GetOrderDetailTool{orders: orders}
}

func (t *GetOrderDetailTool) Name() string { return ToolGetOrderDetail }
func (t *GetOrderDetailTool) Description() string {
	return "Retrieve detailed line items, totals, coupon usage, and current status of an order owned by the authenticated customer. Accepts either an internal order ID or a customer-facing order code."
}
func (t *GetOrderDetailTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *GetOrderDetailTool) IsReadOnly() bool       { return true }
func (t *GetOrderDetailTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"order_id"},
		"properties": map[string]any{
			"order_id": map[string]any{
				"type":      "string",
				"minLength": 1,
			},
		},
	}
}

type getOrderDetailArgs struct {
	OrderID string `json:"order_id"`
}

func (t *GetOrderDetailTool) Execute(ctx context.Context, tctx ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.orders == nil {
		return nil, errors.New("get_order_detail: order service is not configured")
	}
	if strings.TrimSpace(tctx.ActorUserID) == "" {
		return nil, apperror.ErrUnauthorized
	}
	var args getOrderDetailArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode get_order_detail args: %w", err)
	}
	orderID := strings.TrimSpace(args.OrderID)
	if orderID == "" {
		return nil, errors.New("order_id is required")
	}

	order, err := t.orders.GetOrderForActor(ctx, orderID, tctx.ActorUserID, tctx.ActorRole)
	if err != nil {
		return nil, err
	}

	type lineView struct {
		ProductID   string  `json:"product_id"`
		ProductCode string  `json:"product_code,omitempty"`
		ProductName string  `json:"product_name,omitempty"`
		Quantity    uint    `json:"quantity"`
		Price       float64 `json:"price"`
	}
	lines := make([]lineView, 0, len(order.Lines))
	for _, l := range order.Lines {
		lv := lineView{
			ProductID: l.ProductID,
			Quantity:  l.Quantity,
			Price:     l.Price,
		}
		if l.Product != nil {
			lv.ProductCode = l.Product.Code
			lv.ProductName = l.Product.Name
		}
		lines = append(lines, lv)
	}

	encoded, err := json.Marshal(map[string]any{
		"id":              order.ID,
		"code":            order.Code,
		"user_id":         order.UserID,
		"status":          string(order.Status),
		"total_price":     order.TotalPrice,
		"discount_amount": order.DiscountAmount,
		"final_price":     order.FinalPrice,
		"coupon_code":     order.CouponCode,
		"lines":           lines,
		"created_at":      order.CreatedAt.UTC(),
		"updated_at":      order.UpdatedAt.UTC(),
	})
	if err != nil {
		return nil, err
	}

	return &ToolResult{
		Content:   string(encoded),
		Untrusted: false,
		Metadata: map[string]any{
			"order_id": order.ID,
			"status":   string(order.Status),
		},
	}, nil
}

// FetchExternalPriceTool calls ExternalPriceFetcher (GoRelay MCP + offline snapshot fallback)
// and wraps returned content in <untrusted_external_price_data>...</untrusted_external_price_data>.
type FetchExternalPriceTool struct {
	fetcher ExternalPriceFetcher
}

// NewFetchExternalPriceTool constructs the fetch_external_price_via_gorelay read-only tool.
func NewFetchExternalPriceTool(fetcher ExternalPriceFetcher) *FetchExternalPriceTool {
	return &FetchExternalPriceTool{fetcher: fetcher}
}

func (t *FetchExternalPriceTool) Name() string { return ToolFetchExternalPrice }
func (t *FetchExternalPriceTool) Description() string {
	return "Fetch a competitor product price page via GoRelay MCP (with offline snapshot fallback) for price-match verification."
}
func (t *FetchExternalPriceTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *FetchExternalPriceTool) IsReadOnly() bool       { return true }
func (t *FetchExternalPriceTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"url"},
		"properties": map[string]any{
			"url": map[string]any{
				"type":      "string",
				"minLength": 1,
			},
		},
	}
}

type fetchExternalPriceArgs struct {
	URL string `json:"url"`
}

func (t *FetchExternalPriceTool) Execute(ctx context.Context, _ ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.fetcher == nil {
		return nil, errors.New("fetch_external_price_via_gorelay: fetcher is not configured")
	}
	var args fetchExternalPriceArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode external price args: %w", err)
	}
	res, err := t.fetcher.FetchPrice(ctx, strings.TrimSpace(args.URL))
	if err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}

	wrapped := wrapUntrustedXML("untrusted_external_price_data", string(encoded))
	return &ToolResult{
		Content:   wrapped,
		Untrusted: true,
		Metadata: map[string]any{
			"source":      res.Source,
			"evidence_id": res.EvidenceID,
			"url":         res.URL,
			"price":       res.Price,
			"currency":    res.Currency,
		},
	}, nil
}

func wrapUntrustedXML(tag, payload string) string {
	closeTag := "</" + tag + ">"
	escapedClose := "<\\/" + tag + ">"
	sanitized := strings.ReplaceAll(payload, closeTag, escapedClose)
	sanitized = strings.ReplaceAll(sanitized, strings.ToUpper(closeTag), escapedClose)
	return fmt.Sprintf("<%s>\n%s\n%s", tag, sanitized, closeTag)
}

func roundCents(v float64) float64 {
	return math.Round(v*100) / 100
}
