package solver

import (
	"context"
	"errors"

	orderModel "goshop/internal/order/model"
)

const (
	// DefaultMaxBundleLines mirrors PlaceOrderReq.Lines `validate:"required,gt=0,lte=5,dive"`.
	DefaultMaxBundleLines = 5
)

// OptimizeMode controls how feasible bundles within budget are ranked.
type OptimizeMode string

const (
	// OptimizeBestValue balances product rating, coupon discount savings, and budget utilization.
	OptimizeBestValue OptimizeMode = "best_value"
	// OptimizeLowestPrice minimizes post-coupon final price while meeting all required slots.
	OptimizeLowestPrice OptimizeMode = "lowest_price"
)

var (
	// ErrNoFeasibleBundle indicates no combination of eligible products satisfies all required
	// slots and constraints within the user's budget.
	ErrNoFeasibleBundle = errors.New("no feasible bundle satisfies all constraints within budget")
	// ErrNoSubstituteWithinConstraints indicates no same-category replacement satisfies stock,
	// rating, keyword, and budget constraints after a 409 INSUFFICIENT_STOCK conflict.
	ErrNoSubstituteWithinConstraints = errors.New("no substitute product satisfies stock, rating, keyword, and budget constraints")
	// ErrMaxBundleLinesExceeded indicates the request requires more lines than allowed (lte=5).
	ErrMaxBundleLinesExceeded = errors.New("bundle lines exceed maximum allowed (lte=5)")
	// ErrInvalidInput indicates missing or invalid solver inputs (such as non-positive budget).
	ErrInvalidInput = errors.New("invalid solver input")
)

// SolverConfig configures deterministic bundle solver bounds.
type SolverConfig struct {
	MaxBundleLines int
}

// WithDefaults normalizes SolverConfig so <= 0 falls back to DefaultMaxBundleLines (5)
// and values above 5 are clamped to align with PlaceOrderReq.Lines lte=5.
func (c SolverConfig) WithDefaults() SolverConfig {
	if c.MaxBundleLines <= 0 || c.MaxBundleLines > DefaultMaxBundleLines {
		c.MaxBundleLines = DefaultMaxBundleLines
	}
	return c
}

// CatalogProduct represents a read-only product snapshot used for bundle planning.
type CatalogProduct struct {
	ID               string  `json:"id"`
	Code             string  `json:"code"`
	Name             string  `json:"name"`
	Description      string  `json:"description,omitempty"`
	ReviewSummary    string  `json:"review_summary,omitempty"`
	CategoryID       string  `json:"category_id"`
	Price            float64 `json:"price"`
	Active           bool    `json:"active"`
	StockQuantity    int     `json:"stock_quantity"`
	ReservedQuantity int     `json:"reserved_quantity"`
	AvgRating        float64 `json:"avg_rating"`
	ReviewCount      int     `json:"review_count"`
}

// AvailableStock returns real-time sellable stock (stock_quantity - reserved_quantity), floored at 0.
func (p CatalogProduct) AvailableStock() int {
	avail := p.StockQuantity - p.ReservedQuantity
	if avail < 0 {
		return 0
	}
	return avail
}

// CatalogReader provides read-only access to catalog products.
type CatalogReader interface {
	ListProductsByCategory(ctx context.Context, categoryID string) ([]CatalogProduct, error)
	GetProductByID(ctx context.Context, productID string) (*CatalogProduct, error)
}

// CouponEvaluator matches internal/order/service.CouponService read/eval methods so
// discount calculations stay 100% identical to order placement.
type CouponEvaluator interface {
	ListActiveForUser(ctx context.Context, userID string) ([]*orderModel.Coupon, error)
	ApplyForUser(ctx context.Context, code, userID string, totalPrice float64) (discountAmount float64, coupon *orderModel.Coupon, err error)
}

// BundleSlot defines a category or candidate requirement in a bundle request.
type BundleSlot struct {
	SlotName            string           `json:"slot_name"`
	CategoryID          string           `json:"category_id,omitempty"`
	CandidateProductIDs []string         `json:"candidate_product_ids,omitempty"`
	Candidates          []CatalogProduct `json:"candidates,omitempty"`
	Quantity            int              `json:"quantity,omitempty"`
	Optional            bool             `json:"optional,omitempty"`
	MaxUnitPrice        float64          `json:"max_unit_price,omitempty"`
	TargetUnitPrice     float64          `json:"target_unit_price,omitempty"`
}

// BundleInput specifies the user's constraints for SolveOptimalBundle.
type BundleInput struct {
	UserID             string       `json:"user_id"`
	Slots              []BundleSlot `json:"slots"`
	Budget             float64      `json:"budget"`
	MinRating          float64      `json:"min_rating,omitempty"`
	AvoidKeywords      []string     `json:"avoid_keywords,omitempty"`
	ExcludedProductIDs []string     `json:"excluded_product_ids,omitempty"`
	OptimizeMode       OptimizeMode `json:"optimize_mode,omitempty"`
	MaxLines           int          `json:"max_lines,omitempty"`
}

// BundleLine represents one selected product line in a solved bundle.
type BundleLine struct {
	SlotName       string  `json:"slot_name"`
	ProductID      string  `json:"product_id"`
	Code           string  `json:"code"`
	Name           string  `json:"name"`
	CategoryID     string  `json:"category_id"`
	Quantity       int     `json:"quantity"`
	UnitPrice      float64 `json:"unit_price"`
	LineTotal      float64 `json:"line_total"`
	AvgRating      float64 `json:"avg_rating"`
	AvailableStock int     `json:"available_stock"`
}

// BundleAlternative captures a runner-up feasible bundle + coupon combination.
type BundleAlternative struct {
	Lines          []BundleLine `json:"lines"`
	CouponCode     string       `json:"coupon_code,omitempty"`
	TotalPrice     float64      `json:"total_price"`
	DiscountAmount float64      `json:"discount_amount"`
	FinalPrice     float64      `json:"final_price"`
	FreeShipping   bool         `json:"free_shipping"`
	AvgRating      float64      `json:"avg_rating"`
	SavingsReason  string       `json:"savings_reason"`
}

// BundleSolution is the deterministic output of SolveOptimalBundle and ReplanAfterInsufficientStock.
type BundleSolution struct {
	Lines                    []BundleLine        `json:"lines"`
	CouponCode               string              `json:"coupon_code,omitempty"`
	TotalPrice               float64             `json:"total_price"`
	DiscountAmount           float64             `json:"discount_amount"`
	FinalPrice               float64             `json:"final_price"`
	FreeShipping             bool                `json:"free_shipping"`
	AvgRating                float64             `json:"avg_rating"`
	SavingsReason            string              `json:"savings_reason"`
	CandidateAlternatives    []BundleAlternative `json:"candidate_alternatives,omitempty"`
	SubstitutedFromProductID string              `json:"substituted_from_product_id,omitempty"`
	SubstitutedToProductID   string              `json:"substituted_to_product_id,omitempty"`
}

// OrderLineInput describes an existing order line prior to a 409 INSUFFICIENT_STOCK conflict.
type OrderLineInput struct {
	ProductID  string  `json:"product_id"`
	CategoryID string  `json:"category_id,omitempty"`
	Quantity   int     `json:"quantity"`
	UnitPrice  float64 `json:"unit_price,omitempty"`
}

// ReplanInput specifies the original order lines, conflicting SKU, and constraints for replanning.
type ReplanInput struct {
	UserID             string           `json:"user_id"`
	OriginalLines      []OrderLineInput `json:"original_lines"`
	ConflictProductID  string           `json:"conflict_product_id"`
	ConflictRequested  int              `json:"conflict_requested,omitempty"`
	Budget             float64          `json:"budget"`
	MinRating          float64          `json:"min_rating,omitempty"`
	AvoidKeywords      []string         `json:"avoid_keywords,omitempty"`
	ExcludedProductIDs []string         `json:"excluded_product_ids,omitempty"`
	OptimizeMode       OptimizeMode     `json:"optimize_mode,omitempty"`
	AllowQtyReduction  bool             `json:"allow_qty_reduction,omitempty"`
}
