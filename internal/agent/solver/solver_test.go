package solver

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	orderModel "goshop/internal/order/model"
	orderSvc "goshop/internal/order/service"
	"goshop/pkg/apperror"
)

type memCatalog struct {
	byCategory map[string][]CatalogProduct
	byID       map[string]CatalogProduct
	err        error
}

func newMemCatalog(products ...CatalogProduct) *memCatalog {
	mc := &memCatalog{
		byCategory: make(map[string][]CatalogProduct),
		byID:       make(map[string]CatalogProduct, len(products)),
	}
	for _, p := range products {
		mc.byID[p.ID] = p
		mc.byCategory[p.CategoryID] = append(mc.byCategory[p.CategoryID], p)
	}
	return mc
}

func (m *memCatalog) ListProductsByCategory(ctx context.Context, categoryID string) ([]CatalogProduct, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	items := m.byCategory[categoryID]
	out := make([]CatalogProduct, len(items))
	copy(out, items)
	return out, nil
}

func (m *memCatalog) GetProductByID(ctx context.Context, productID string) (*CatalogProduct, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.err != nil {
		return nil, m.err
	}
	p, ok := m.byID[productID]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := p
	return &cp, nil
}

type memCouponRepo struct {
	coupons map[string]*orderModel.Coupon
	getErr  error
	listErr error
}

func newMemCouponRepo(coupons ...*orderModel.Coupon) *memCouponRepo {
	m := &memCouponRepo{coupons: make(map[string]*orderModel.Coupon, len(coupons))}
	for _, c := range coupons {
		m.coupons[c.Code] = c
	}
	return m
}

func (r *memCouponRepo) GetByCode(ctx context.Context, code string) (*orderModel.Coupon, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.getErr != nil {
		return nil, r.getErr
	}
	c, ok := r.coupons[code]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	return c, nil
}

func (r *memCouponRepo) Create(context.Context, *orderModel.Coupon) error { return nil }
func (r *memCouponRepo) IncrUsedCount(context.Context, string) error       { return nil }
func (r *memCouponRepo) IncrUsedCountForUser(context.Context, string, string) error {
	return nil
}
func (r *memCouponRepo) IssueCompensationCouponInTx(context.Context, *orderModel.Coupon) error {
	return nil
}

func (r *memCouponRepo) ListActive(ctx context.Context, userID string, now time.Time) ([]*orderModel.Coupon, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.listErr != nil {
		return nil, r.listErr
	}
	var out []*orderModel.Coupon
	for _, c := range r.coupons {
		if c.DeletedAt != nil {
			continue
		}
		if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
			continue
		}
		if c.MaxUsage > 0 && c.UsedCount >= c.MaxUsage {
			continue
		}
		if c.AssignedUserID != nil && *c.AssignedUserID != "" && *c.AssignedUserID != userID {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func testTierCoupons() []*orderModel.Coupon {
	future := time.Now().Add(24 * time.Hour)
	return []*orderModel.Coupon{
		{ID: "c-50", Code: "SAVE10_50", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 10, MinOrderAmount: 50, MaxUsage: 100, ExpiresAt: &future},
		{ID: "c-120", Code: "SAVE25_120", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 25, MinOrderAmount: 120, MaxUsage: 100, ExpiresAt: &future},
		{ID: "c-150", Code: "PCT15_150", DiscountType: orderModel.DiscountTypePercentage, DiscountValue: 15, MinOrderAmount: 150, MaxUsage: 100, ExpiresAt: &future},
		{ID: "c-200", Code: "SAVE45_200", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 45, MinOrderAmount: 200, MaxUsage: 100, ExpiresAt: &future},
		{ID: "c-300", Code: "PCT20_300", DiscountType: orderModel.DiscountTypePercentage, DiscountValue: 20, MinOrderAmount: 300, MaxUsage: 100, ExpiresAt: &future},
		{ID: "c-350", Code: "SAVE80_350", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 80, MinOrderAmount: 350, MaxUsage: 100, ExpiresAt: &future},
	}
}

func TestSolverConfig_WithDefaults(t *testing.T) {
	assert.Equal(t, 5, (SolverConfig{}).WithDefaults().MaxBundleLines)
	assert.Equal(t, 5, (SolverConfig{MaxBundleLines: -2}).WithDefaults().MaxBundleLines)
	assert.Equal(t, 5, (SolverConfig{MaxBundleLines: 99}).WithDefaults().MaxBundleLines)
	assert.Equal(t, 3, (SolverConfig{MaxBundleLines: 3}).WithDefaults().MaxBundleLines)
}

func TestSolveOptimalBundle_MultiTierCouponBoundaries(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))

	cases := []struct {
		name         string
		price        float64
		budget       float64
		wantCoupon   string
		wantDiscount float64
		wantFinal    float64
	}{
		{
			name:         "120 triggers SAVE25_120",
			price:        120.00,
			budget:       120.00,
			wantCoupon:   "SAVE25_120",
			wantDiscount: 25.00,
			wantFinal:    95.00,
		},
		{
			name:         "150 prefers SAVE25_120 (25) over PCT15_150 (22.50)",
			price:        150.00,
			budget:       150.00,
			wantCoupon:   "SAVE25_120",
			wantDiscount: 25.00,
			wantFinal:    125.00,
		},
		{
			name:         "170 prefers PCT15_150 (25.50) over SAVE25_120 (25.00)",
			price:        170.00,
			budget:       170.00,
			wantCoupon:   "PCT15_150",
			wantDiscount: 25.50,
			wantFinal:    144.50,
		},
		{
			name:         "200 triggers SAVE45_200 (45) over PCT15_150 (30)",
			price:        200.00,
			budget:       200.00,
			wantCoupon:   "SAVE45_200",
			wantDiscount: 45.00,
			wantFinal:    155.00,
		},
		{
			name:         "300 prefers PCT20_300 (60) over SAVE45_200 (45)",
			price:        300.00,
			budget:       300.00,
			wantCoupon:   "PCT20_300",
			wantDiscount: 60.00,
			wantFinal:    240.00,
		},
		{
			name:         "350 prefers SAVE80_350 (80) over PCT20_300 (70)",
			price:        350.00,
			budget:       350.00,
			wantCoupon:   "SAVE80_350",
			wantDiscount: 80.00,
			wantFinal:    270.00,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prod := CatalogProduct{
				ID: "p-tier", Code: "PTIER", Name: "Tier Item", CategoryID: "cat-elec",
				Price: tc.price, Active: true, StockQuantity: 10, ReservedQuantity: 0, AvgRating: 4.8,
			}
			s, err := NewSolver(SolverConfig{}, newMemCatalog(prod), couponSvc)
			require.NoError(t, err)

			sol, err := s.SolveOptimalBundle(ctx, BundleInput{
				UserID: "user-1",
				Budget: tc.budget,
				Slots:  []BundleSlot{{SlotName: "item", CategoryID: "cat-elec"}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantCoupon, sol.CouponCode)
			assert.InDelta(t, tc.wantDiscount, sol.DiscountAmount, 1e-9)
			assert.Equal(t, tc.wantFinal, sol.FinalPrice)
			assert.True(t, sol.FreeShipping)
			assert.Contains(t, sol.SavingsReason, "免邮")
		})
	}
}

func TestSolveOptimalBundle_FiltersStockRatingKeywordsAndInactive(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))

	cat := newMemCatalog(
		// Reserved == Stock => available 0 -> must be skipped
		CatalogProduct{ID: "p-zero", Code: "P0", Name: "Out of Stock", CategoryID: "cat-a", Price: 120, Active: true, StockQuantity: 5, ReservedQuantity: 5, AvgRating: 5.0},
		// Insufficient for qty=2 (available 1 < 2) -> must be skipped when qty=2
		CatalogProduct{ID: "p-lowqty", Code: "P1", Name: "Only One Left", CategoryID: "cat-a", Price: 60, Active: true, StockQuantity: 3, ReservedQuantity: 2, AvgRating: 4.9},
		// Inactive -> skipped
		CatalogProduct{ID: "p-inactive", Code: "P2", Name: "Inactive", CategoryID: "cat-a", Price: 60, Active: false, StockQuantity: 20, ReservedQuantity: 0, AvgRating: 4.9},
		// Low rating -> skipped
		CatalogProduct{ID: "p-lowrate", Code: "P3", Name: "Low Rated", CategoryID: "cat-a", Price: 60, Active: true, StockQuantity: 20, ReservedQuantity: 0, AvgRating: 3.5},
		// Avoid keyword in review summary -> skipped
		CatalogProduct{ID: "p-avoid", Code: "P4", Name: "Headset", ReviewSummary: "缺点：夏季佩戴闷耳明显", CategoryID: "cat-a", Price: 60, Active: true, StockQuantity: 20, ReservedQuantity: 0, AvgRating: 4.8},
		// Eligible SKU
		CatalogProduct{ID: "p-good", Code: "P5", Name: "Clean Studio Headset", Description: "Breathable earpads", CategoryID: "cat-a", Price: 65, Active: true, StockQuantity: 10, ReservedQuantity: 4, AvgRating: 4.6},
	)

	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	sol, err := s.SolveOptimalBundle(ctx, BundleInput{
		UserID:        "user-1",
		Budget:        120,
		MinRating:     4.2,
		AvoidKeywords: []string{"闷耳"},
		Slots: []BundleSlot{
			{SlotName: "headset", CategoryID: "cat-a", Quantity: 2},
		},
	})
	require.NoError(t, err)
	require.Len(t, sol.Lines, 1)
	assert.Equal(t, "p-good", sol.Lines[0].ProductID)
	assert.Equal(t, 6, sol.Lines[0].AvailableStock)
	assert.Equal(t, 130.00, sol.TotalPrice)
	assert.Equal(t, "SAVE25_120", sol.CouponCode)
	assert.Equal(t, 105.00, sol.FinalPrice)
}

func TestSolveOptimalBundle_MaxLinesValidationAndTruncation(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo())

	prods := []CatalogProduct{
		{ID: "p1", CategoryID: "c1", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
		{ID: "p2", CategoryID: "c2", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
		{ID: "p3", CategoryID: "c3", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
		{ID: "p4", CategoryID: "c4", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
		{ID: "p5", CategoryID: "c5", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
		{ID: "p6", CategoryID: "c6", Price: 10, Active: true, StockQuantity: 10, AvgRating: 4.5},
	}
	s, err := NewSolver(SolverConfig{MaxBundleLines: 10}, newMemCatalog(prods...), couponSvc)
	require.NoError(t, err)

	// 6 required slots must fail lte=5 enforcement
	_, err = s.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1",
		Budget: 200,
		Slots: []BundleSlot{
			{CategoryID: "c1"}, {CategoryID: "c2"}, {CategoryID: "c3"},
			{CategoryID: "c4"}, {CategoryID: "c5"}, {CategoryID: "c6"},
		},
	})
	require.ErrorIs(t, err, ErrMaxBundleLinesExceeded)

	// 3 required + 3 optional slots must truncate to <= 5 lines
	sol, err := s.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1",
		Budget: 200,
		Slots: []BundleSlot{
			{CategoryID: "c1"}, {CategoryID: "c2"}, {CategoryID: "c3"},
			{CategoryID: "c4", Optional: true},
			{CategoryID: "c5", Optional: true},
			{CategoryID: "c6", Optional: true},
		},
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(sol.Lines), 5)
	assert.Equal(t, 5, len(sol.Lines))
}

func TestSolveOptimalBundle_NoFeasibleAndValidationErrors(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))
	cat := newMemCatalog(
		CatalogProduct{ID: "p-exp", CategoryID: "c1", Price: 500, Active: true, StockQuantity: 10, AvgRating: 4.8},
	)
	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	_, err = s.SolveOptimalBundle(ctx, BundleInput{UserID: "u1", Budget: 0, Slots: []BundleSlot{{CategoryID: "c1"}}})
	require.ErrorIs(t, err, ErrInvalidInput)

	_, err = s.SolveOptimalBundle(ctx, BundleInput{UserID: "u1", Budget: 100, Slots: []BundleSlot{{CategoryID: "c1"}}})
	require.ErrorIs(t, err, ErrNoFeasibleBundle)
}

func TestSolveOptimalBundle_PropagatesNonBusinessErrors(t *testing.T) {
	couponSvc := orderSvc.NewCouponService(validation.New(), &memCouponRepo{
		coupons: map[string]*orderModel.Coupon{
			"SAVE10_50": testTierCoupons()[0],
		},
		getErr: errors.New("pg connection reset by peer"),
	})
	cat := newMemCatalog(
		CatalogProduct{ID: "p1", CategoryID: "c1", Price: 80, Active: true, StockQuantity: 10, AvgRating: 4.8},
	)
	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	// DB error wrapped inside ErrNotFound by CouponService.ApplyForUser MUST NOT be swallowed.
	_, err = s.SolveOptimalBundle(context.Background(), BundleInput{
		UserID: "u1",
		Budget: 100,
		Slots:  []BundleSlot{{CategoryID: "c1"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pg connection reset by peer")

	// Canceled context must propagate immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.SolveOptimalBundle(canceledCtx, BundleInput{
		UserID: "u1",
		Budget: 100,
		Slots:  []BundleSlot{{CategoryID: "c1"}},
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestSolveOptimalBundle_LowestPriceVsBestValueDeterminism(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))
	cat := newMemCatalog(
		CatalogProduct{ID: "p-cheap", Code: "P1", Name: "Budget Item", CategoryID: "c1", Price: 60, Active: true, StockQuantity: 10, AvgRating: 3.8},
		CatalogProduct{ID: "p-mid", Code: "P2", Name: "Value Item", CategoryID: "c1", Price: 120, Active: true, StockQuantity: 10, AvgRating: 5.0},
	)
	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	lowest, err := s.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1", Budget: 130, OptimizeMode: OptimizeLowestPrice, Slots: []BundleSlot{{CategoryID: "c1"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "p-cheap", lowest.Lines[0].ProductID)
	assert.Equal(t, 50.00, lowest.FinalPrice)

	bestVal, err := s.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1", Budget: 130, OptimizeMode: OptimizeBestValue, Slots: []BundleSlot{{CategoryID: "c1"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "p-mid", bestVal.Lines[0].ProductID)
	assert.Equal(t, "SAVE25_120", bestVal.CouponCode)
	assert.Equal(t, 95.00, bestVal.FinalPrice)
	assert.NotEmpty(t, bestVal.CandidateAlternatives)
}

func TestSolveOptimalBundle_ParetoDominanceAndSameCategoryTwoSlots(t *testing.T) {
	ctx := context.Background()
	future := time.Now().Add(24 * time.Hour)
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(
		&orderModel.Coupon{ID: "c-120", Code: "SAVE25_120", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 25, MinOrderAmount: 120, MaxUsage: 100, ExpiresAt: &future},
	))

	// Pareto dominance counterexample:
	// Plan A ($120, -$25 => $95, rating 4.9) strictly dominates Plan B ($195, -$25 => $170, rating 4.7).
	catPareto := newMemCatalog(
		CatalogProduct{ID: "p-dom-a", Code: "PA", Name: "Dominant A", CategoryID: "c1", Price: 120, Active: true, StockQuantity: 10, AvgRating: 4.9},
		CatalogProduct{ID: "p-dom-b", Code: "PB", Name: "Dominated B", CategoryID: "c1", Price: 195, Active: true, StockQuantity: 10, AvgRating: 4.7},
	)
	sPareto, err := NewSolver(SolverConfig{}, catPareto, couponSvc)
	require.NoError(t, err)

	sol, err := sPareto.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1", Budget: 200, OptimizeMode: OptimizeBestValue, Slots: []BundleSlot{{CategoryID: "c1"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "p-dom-a", sol.Lines[0].ProductID)
	assert.Equal(t, 95.00, sol.FinalPrice)

	// Same-category 2-slot low-budget test with large candidate pool to ensure cheapest pair isn't lost to dedup.
	var many []CatalogProduct
	for i := 0; i < 60; i++ {
		many = append(many, CatalogProduct{
			ID:         string(rune('a'+i/26)) + string(rune('a'+i%26)),
			Code:       "P",
			Name:       "Item",
			CategoryID: "c-same",
			Price:      float64(25 + i*10),
			Active:     true,
			StockQuantity: 10,
			AvgRating:  4.5,
		})
	}
	sSame, err := NewSolver(SolverConfig{}, newMemCatalog(many...), couponSvc)
	require.NoError(t, err)

	solSame, err := sSame.SolveOptimalBundle(ctx, BundleInput{
		UserID: "u1",
		Budget: 65,
		Slots: []BundleSlot{
			{SlotName: "pick-1", CategoryID: "c-same"},
			{SlotName: "pick-2", CategoryID: "c-same"},
		},
	})
	require.NoError(t, err)
	require.Len(t, solSame.Lines, 2)
	assert.NotEqual(t, solSame.Lines[0].ProductID, solSame.Lines[1].ProductID)
	assert.Equal(t, 60.00, solSame.FinalPrice)
}

func TestReplanAfterInsufficientStock_SubstitutesAndRecomputesCoupon(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))
	cat := newMemCatalog(
		// Conflict SKU now has 0 available stock (stock == reserved)
		CatalogProduct{ID: "p-conflict", Code: "PC", Name: "Sony WH-1000XM5", CategoryID: "cat-elec", Price: 349.99, Active: true, StockQuantity: 5, ReservedQuantity: 5, AvgRating: 4.8},
		// Low-rated cheaper substitute -> must be filtered out by MinRating=4.2
		CatalogProduct{ID: "p-bad-rate", Code: "PB", Name: "Cheap Cans", CategoryID: "cat-elec", Price: 249.99, Active: true, StockQuantity: 10, ReservedQuantity: 0, AvgRating: 3.5},
		// Avoid keyword substitute -> must be filtered out
		CatalogProduct{ID: "p-avoid", Code: "PA", Name: "Heavy Clamping Headphones", Description: "闷耳明显", CategoryID: "cat-elec", Price: 299.99, Active: true, StockQuantity: 10, ReservedQuantity: 0, AvgRating: 4.9},
		// Valid close-price substitute
		CatalogProduct{ID: "p-sub", Code: "PS", Name: "Sony WH-1000XM4", CategoryID: "cat-elec", Price: 279.99, Active: true, StockQuantity: 12, ReservedQuantity: 2, AvgRating: 4.7},
		// Second line kept in bundle
		CatalogProduct{ID: "p-book", Code: "BK", Name: "DDIA", CategoryID: "cat-books", Price: 54.99, Active: true, StockQuantity: 20, ReservedQuantity: 0, AvgRating: 4.9},
	)

	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	// Original: 349.99 + 54.99 = 404.98 (would use PCT20_300 or SAVE80_350).
	// After 409 on p-conflict, substitute p-sub (279.99) + p-book (54.99) = 334.98 -> optimal coupon becomes PCT20_300 (20% off = 66.996, Final = 267.98).
	sol, err := s.ReplanAfterInsufficientStock(ctx, ReplanInput{
		UserID: "user-1",
		OriginalLines: []OrderLineInput{
			{ProductID: "p-conflict", Quantity: 1},
			{ProductID: "p-book", Quantity: 1},
		},
		ConflictProductID: "p-conflict",
		Budget:            330.00,
		MinRating:         4.2,
		AvoidKeywords:     []string{"闷耳"},
	})
	require.NoError(t, err)
	assert.Equal(t, "p-conflict", sol.SubstitutedFromProductID)
	assert.Equal(t, "p-sub", sol.SubstitutedToProductID)
	assert.Equal(t, "PCT20_300", sol.CouponCode)
	assert.Equal(t, 334.98, sol.TotalPrice)
	assert.Equal(t, 267.98, sol.FinalPrice)
	assert.LessOrEqual(t, sol.FinalPrice, 330.00)
	assert.True(t, strings.Contains(sol.SavingsReason, "p-sub"))

	// When no substitute fits within tight budget, must return ErrNoSubstituteWithinConstraints (never force over-budget).
	_, err = s.ReplanAfterInsufficientStock(ctx, ReplanInput{
		UserID: "user-1",
		OriginalLines: []OrderLineInput{
			{ProductID: "p-conflict", Quantity: 1},
			{ProductID: "p-book", Quantity: 1},
		},
		ConflictProductID: "p-conflict",
		Budget:            100.00,
		MinRating:         4.2,
	})
	require.ErrorIs(t, err, ErrNoSubstituteWithinConstraints)
}

func TestReplanAfterInsufficientStock_PropagatesDBErrorAndChecksAppError(t *testing.T) {
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))
	cat := newMemCatalog(
		CatalogProduct{ID: "p1", CategoryID: "c1", Price: 100, Active: true, StockQuantity: 5, ReservedQuantity: 5, AvgRating: 4.5},
	)
	cat.err = errors.New("db timeout")
	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	_, err = s.ReplanAfterInsufficientStock(context.Background(), ReplanInput{
		UserID:            "u1",
		OriginalLines:     []OrderLineInput{{ProductID: "p1", Quantity: 1}},
		ConflictProductID: "p1",
		Budget:            120,
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrNoSubstituteWithinConstraints))
	assert.Contains(t, err.Error(), "db timeout")

	// Also verify direct AppError NotFound (without DB error) is skippable in coupon evaluator.
	assert.True(t, isSkippableCouponErr(context.Background(), apperror.ErrCouponMinOrder))
	assert.True(t, isSkippableCouponErr(context.Background(), apperror.ErrNotFound))
	assert.False(t, isSkippableCouponErr(context.Background(), apperror.Wrap(apperror.ErrNotFound, errors.New("dial tcp timeout"))))
	assert.True(t, math.Abs(roundCents(129.98000000000002)-129.98) == 0)
}

func TestReplanAfterInsufficientStock_FourLineTightBudgetNoFalseNegative(t *testing.T) {
	ctx := context.Background()
	couponSvc := orderSvc.NewCouponService(validation.New(), newMemCouponRepo(testTierCoupons()...))

	// Exact reproduction of reviewer counterexample:
	// 4 lines: prod-004 ($349.99, conflict) + 3 books ($44.99 + $39.99 + $54.99 = $139.97), budget $308.00.
	// Several close-priced electronics ($249.99-$379.99) exceed budget after discount, while $199.99 fits ($339.96 -> PCT20_300 => $271.97).
	cat := newMemCatalog(
		CatalogProduct{ID: "prod-004", Code: "P4", Name: "Sony WH-1000XM5", CategoryID: "cat-elec", Price: 349.99, Active: true, StockQuantity: 5, ReservedQuantity: 5, AvgRating: 4.8},
		CatalogProduct{ID: "prod-028", Code: "P28", Name: "Bose QC Ultra", CategoryID: "cat-elec", Price: 379.99, Active: true, StockQuantity: 10, AvgRating: 4.7},
		CatalogProduct{ID: "prod-047", Code: "P47", Name: "CalDigit TS4", CategoryID: "cat-elec", Price: 379.99, Active: true, StockQuantity: 10, AvgRating: 4.8},
		CatalogProduct{ID: "prod-046", Code: "P46", Name: "Kindle Scribe", CategoryID: "cat-elec", Price: 339.99, Active: true, StockQuantity: 10, AvgRating: 4.7},
		CatalogProduct{ID: "prod-026", Code: "P26", Name: "Sony WH-1000XM4", CategoryID: "cat-elec", Price: 279.99, Active: true, StockQuantity: 10, AvgRating: 4.7},
		CatalogProduct{ID: "prod-027", Code: "P27", Name: "Sony WF-1000XM5", CategoryID: "cat-elec", Price: 249.99, Active: true, StockQuantity: 10, AvgRating: 4.6},
		CatalogProduct{ID: "prod-029", Code: "P29", Name: "Bose QC 45", CategoryID: "cat-elec", Price: 249.99, Active: true, StockQuantity: 10, AvgRating: 4.6},
		CatalogProduct{ID: "prod-039", Code: "P39", Name: "Keychron Q1 Pro", CategoryID: "cat-elec", Price: 199.99, Active: true, StockQuantity: 15, AvgRating: 4.8},
		CatalogProduct{ID: "prod-020", Code: "P20", Name: "Pragmatic", CategoryID: "cat-books", Price: 44.99, Active: true, StockQuantity: 20, AvgRating: 4.9},
		CatalogProduct{ID: "prod-021", Code: "P21", Name: "Clean Code", CategoryID: "cat-books", Price: 39.99, Active: true, StockQuantity: 20, AvgRating: 4.8},
		CatalogProduct{ID: "prod-022", Code: "P22", Name: "DDIA", CategoryID: "cat-books", Price: 54.99, Active: true, StockQuantity: 20, AvgRating: 4.9},
	)

	s, err := NewSolver(SolverConfig{}, cat, couponSvc)
	require.NoError(t, err)

	sol, err := s.ReplanAfterInsufficientStock(ctx, ReplanInput{
		UserID: "user-1",
		OriginalLines: []OrderLineInput{
			{ProductID: "prod-004", Quantity: 1},
			{ProductID: "prod-020", Quantity: 1},
			{ProductID: "prod-021", Quantity: 1},
			{ProductID: "prod-022", Quantity: 1},
		},
		ConflictProductID: "prod-004",
		Budget:            308.00,
		MinRating:         4.0,
	})
	require.NoError(t, err)
	assert.Equal(t, "prod-004", sol.SubstitutedFromProductID)
	assert.Equal(t, "prod-039", sol.SubstitutedToProductID)
	assert.Equal(t, "PCT20_300", sol.CouponCode)
	assert.Equal(t, 339.96, sol.TotalPrice)
	assert.Equal(t, 271.97, sol.FinalPrice)
	assert.LessOrEqual(t, sol.FinalPrice, 308.00)
}
