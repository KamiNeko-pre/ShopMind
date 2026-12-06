//go:build integration

package agent_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/cmd/seed/seeder"
	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/solver"
	"goshop/internal/agent/tools"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/tests/testutil"
)

type pgCatalogReader struct {
	db              dbs.Database
	orderProdReader orderRepo.ProductRepository
}

type catalogRow struct {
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
}

func (r *pgCatalogReader) ListProductsByCategory(ctx context.Context, categoryID string) ([]solver.CatalogProduct, error) {
	var rows []catalogRow
	if err := r.db.GetDB().WithContext(ctx).Raw(`
		SELECT id, code, name, description, COALESCE(category_id, '') AS category_id,
		       price, active, stock_quantity, reserved_quantity, avg_rating, review_count
		FROM products
		WHERE deleted_at IS NULL AND category_id = ?
		ORDER BY id ASC
	`, categoryID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]solver.CatalogProduct, 0, len(rows))
	for _, row := range rows {
		out = append(out, solver.CatalogProduct{
			ID:               row.ID,
			Code:             row.Code,
			Name:             row.Name,
			Description:      row.Description,
			CategoryID:       row.CategoryID,
			Price:            row.Price,
			Active:           row.Active,
			StockQuantity:    row.StockQuantity,
			ReservedQuantity: row.ReservedQuantity,
			AvgRating:        row.AvgRating,
			ReviewCount:      row.ReviewCount,
		})
	}
	return out, nil
}

func (r *pgCatalogReader) GetProductByID(ctx context.Context, productID string) (*solver.CatalogProduct, error) {
	// Cross-verify live stock/price via the real orderRepo.ProductRepository as well.
	orderProd, err := r.orderProdReader.GetProductByID(ctx, productID)
	if err != nil {
		return nil, err
	}
	var row catalogRow
	if err := r.db.GetDB().WithContext(ctx).Raw(`
		SELECT id, code, name, description, COALESCE(category_id, '') AS category_id,
		       price, active, stock_quantity, reserved_quantity, avg_rating, review_count
		FROM products
		WHERE deleted_at IS NULL AND id = ?
	`, productID).Scan(&row).Error; err != nil {
		return nil, err
	}
	return &solver.CatalogProduct{
		ID:               orderProd.ID,
		Code:             orderProd.Code,
		Name:             orderProd.Name,
		Description:      orderProd.Description,
		CategoryID:       row.CategoryID,
		Price:            orderProd.Price,
		Active:           orderProd.Active,
		StockQuantity:    orderProd.StockQuantity,
		ReservedQuantity: orderProd.ReservedQuantity,
		AvgRating:        row.AvgRating,
		ReviewCount:      row.ReviewCount,
	}, nil
}

func TestSolver_FiveBudgetsExactCouponParityAnd409Replan(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	stats, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)
	require.Equal(t, 125, stats.ProductsUpserted)
	require.Equal(t, 9, stats.CouponsUpserted)

	orderProdRepo := orderRepo.NewProductRepository(db)
	couponRepo := orderRepo.NewCouponRepository(db)
	couponSvc := orderSvc.NewCouponService(validation.New(), couponRepo)
	catalog := &pgCatalogReader{db: db, orderProdReader: orderProdRepo}

	bundleSolver, err := solver.NewSolver(solver.SolverConfig{MaxBundleLines: 5}, catalog, couponSvc)
	require.NoError(t, err)

	const testUserID = "user-customer"

	t.Run("FiveBudgetScenariosMatchCouponServiceExactly", func(t *testing.T) {
		scenarios := []struct {
			name      string
			budget    float64
			minRating float64
			slots     []solver.BundleSlot
		}{
			{
				name:      "Budget_60_Books_Beauty",
				budget:    60.00,
				minRating: 4.0,
				slots: []solver.BundleSlot{
					{SlotName: "book", CategoryID: "cat-books"},
					{SlotName: "skincare", CategoryID: "cat-beauty"},
				},
			},
			{
				name:      "Budget_130_Clothing_Books",
				budget:    130.00,
				minRating: 4.0,
				slots: []solver.BundleSlot{
					{SlotName: "apparel", CategoryID: "cat-clothing"},
					{SlotName: "book", CategoryID: "cat-books"},
				},
			},
			{
				name:      "Budget_210_Home_Sports",
				budget:    210.00,
				minRating: 4.0,
				slots: []solver.BundleSlot{
					{SlotName: "home", CategoryID: "cat-home"},
					{SlotName: "sports", CategoryID: "cat-sports"},
				},
			},
			{
				name:      "Budget_360_Electronics_Books_Beauty",
				budget:    360.00,
				minRating: 4.0,
				slots: []solver.BundleSlot{
					{SlotName: "electronics", CategoryID: "cat-electronics"},
					{SlotName: "book", CategoryID: "cat-books"},
					{SlotName: "beauty", CategoryID: "cat-beauty"},
				},
			},
			{
				name:      "Budget_500_Electronics_Sports_Home",
				budget:    500.00,
				minRating: 4.0,
				slots: []solver.BundleSlot{
					{SlotName: "electronics", CategoryID: "cat-electronics"},
					{SlotName: "sports", CategoryID: "cat-sports"},
					{SlotName: "home", CategoryID: "cat-home"},
				},
			},
		}

		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				sol, err := bundleSolver.SolveOptimalBundle(ctx, solver.BundleInput{
					UserID:    testUserID,
					Budget:    sc.budget,
					MinRating: sc.minRating,
					Slots:     sc.slots,
				})
				require.NoError(t, err)
				require.NotNil(t, sol)
				assert.Greater(t, len(sol.Lines), 0)
				assert.LessOrEqual(t, len(sol.Lines), 5)
				assert.LessOrEqual(t, sol.FinalPrice, sc.budget)
				assert.True(t, sol.FreeShipping)

				// Verify every line against real orderRepo.ProductRepository.
				for _, line := range sol.Lines {
					p, err := orderProdRepo.GetProductByID(ctx, line.ProductID)
					require.NoError(t, err)
					assert.True(t, p.Active)
					avail := p.StockQuantity - p.ReservedQuantity
					assert.Greater(t, avail, 0)
					assert.GreaterOrEqual(t, avail, line.Quantity)
					assert.GreaterOrEqual(t, line.AvgRating, sc.minRating)
				}

				// Verify exact parity (0.00 diff) with direct CouponService.ApplyForUser call.
				var directDiscount float64
				if sol.CouponCode != "" {
					var appliedCoupon any
					directDiscount, appliedCoupon, err = couponSvc.ApplyForUser(ctx, sol.CouponCode, testUserID, sol.TotalPrice)
					require.NoError(t, err)
					require.NotNil(t, appliedCoupon)
				}
				expectedFinal := math.Round((sol.TotalPrice-directDiscount)*100) / 100
				assert.Equal(t, 0.0, math.Abs(sol.DiscountAmount-directDiscount), "discount must match CouponService.ApplyForUser with 0.00 error")
				assert.Equal(t, 0.0, math.Abs(sol.FinalPrice-expectedFinal), "final_price must match rounded CouponService result with 0.00 error")

				lineDesc := make([]string, 0, len(sol.Lines))
				for _, l := range sol.Lines {
					lineDesc = append(lineDesc, fmt.Sprintf("%s($%.2f,avail=%d)", l.ProductID, l.UnitPrice, l.AvailableStock))
				}
				t.Logf("[%s] budget=$%.2f lines=%v total=$%.2f coupon=%s discount=$%.2f final=$%.2f directDiscount=$%.4f",
					sc.name, sc.budget, lineDesc, sol.TotalPrice, sol.CouponCode, sol.DiscountAmount, sol.FinalPrice, directDiscount)
			})
		}
	})

	t.Run("Real409InsufficientStock_ReplansToSameCategoryAndRecomputesCoupon", func(t *testing.T) {
		const conflictProductID = "prod-004" // Sony WH-1000XM5 ($349.99, cat-electronics)
		const keptProductID = "prod-020"     // The Pragmatic Programmer ($44.99, cat-books)

		beforeProd, err := orderProdRepo.GetProductByID(ctx, conflictProductID)
		require.NoError(t, err)
		remainingAvail := beforeProd.StockQuantity - beforeProd.ReservedQuantity
		require.Greater(t, remainingAvail, 0)

		// Drain all remaining sellable stock via real ReserveStock so available == 0.
		require.NoError(t, orderProdRepo.ReserveStock(ctx, conflictProductID, remainingAvail))
		// Verify next ReserveStock fails with ErrInsufficientStock (the 409 trigger in PlaceOrderInTx).
		reserveErr := orderProdRepo.ReserveStock(ctx, conflictProductID, 1)
		require.True(t, errors.Is(reserveErr, orderRepo.ErrInsufficientStock))

		// Replan with budget $335 and MinRating 4.0.
		replanned, err := bundleSolver.ReplanAfterInsufficientStock(ctx, solver.ReplanInput{
			UserID: testUserID,
			OriginalLines: []solver.OrderLineInput{
				{ProductID: conflictProductID, Quantity: 1},
				{ProductID: keptProductID, Quantity: 1},
			},
			ConflictProductID: conflictProductID,
			Budget:            335.00,
			MinRating:         4.0,
		})
		require.NoError(t, err)
		require.NotNil(t, replanned)
		assert.Equal(t, conflictProductID, replanned.SubstitutedFromProductID)
		assert.NotEmpty(t, replanned.SubstitutedToProductID)
		assert.NotEqual(t, conflictProductID, replanned.SubstitutedToProductID)
		assert.LessOrEqual(t, replanned.FinalPrice, 335.00)
		assert.NotEmpty(t, replanned.CouponCode)

		// Verify substitute is in cat-electronics and has available stock > 0.
		subProd, err := catalog.GetProductByID(ctx, replanned.SubstitutedToProductID)
		require.NoError(t, err)
		assert.Equal(t, "cat-electronics", subProd.CategoryID)
		assert.Greater(t, subProd.AvailableStock(), 0)
		assert.GreaterOrEqual(t, subProd.AvgRating, 4.0)

		// Verify recomputed coupon matches CouponService.ApplyForUser with 0.00 diff.
		directDiscount, _, err := couponSvc.ApplyForUser(ctx, replanned.CouponCode, testUserID, replanned.TotalPrice)
		require.NoError(t, err)
		expectedFinal := math.Round((replanned.TotalPrice-directDiscount)*100) / 100
		assert.Equal(t, 0.0, math.Abs(replanned.DiscountAmount-directDiscount))
		assert.Equal(t, 0.0, math.Abs(replanned.FinalPrice-expectedFinal))

		t.Logf("[409 Replan] conflict=%s -> substitute=%s (%s, $%.2f) + %s | total=$%.2f coupon=%s discount=$%.2f final=$%.2f",
			replanned.SubstitutedFromProductID, replanned.SubstitutedToProductID, subProd.Name, subProd.Price,
			keptProductID, replanned.TotalPrice, replanned.CouponCode, replanned.DiscountAmount, replanned.FinalPrice)

		// 4-line tight-budget replan regression: keeping 3 books ($139.97) with $308.00 budget must
		// NOT truncate away affordable electronics substitutes like prod-039 ($199.99 => $339.96, PCT20_300 => $271.97).
		replanned4Line, err := bundleSolver.ReplanAfterInsufficientStock(ctx, solver.ReplanInput{
			UserID: testUserID,
			OriginalLines: []solver.OrderLineInput{
				{ProductID: conflictProductID, Quantity: 1},
				{ProductID: "prod-020", Quantity: 1},
				{ProductID: "prod-021", Quantity: 1},
				{ProductID: "prod-022", Quantity: 1},
			},
			ConflictProductID: conflictProductID,
			Budget:            308.00,
			MinRating:         4.0,
		})
		require.NoError(t, err)
		assert.Equal(t, conflictProductID, replanned4Line.SubstitutedFromProductID)
		assert.NotEmpty(t, replanned4Line.SubstitutedToProductID)
		assert.LessOrEqual(t, replanned4Line.FinalPrice, 308.00)
		t.Logf("[4-Line 409 Replan] budget=$308.00 conflict=%s -> substitute=%s total=$%.2f coupon=%s discount=$%.4f final=$%.2f",
			replanned4Line.SubstitutedFromProductID, replanned4Line.SubstitutedToProductID,
			replanned4Line.TotalPrice, replanned4Line.CouponCode, replanned4Line.DiscountAmount, replanned4Line.FinalPrice)

		// Tight impossible budget must return ErrNoSubstituteWithinConstraints.
		_, err = bundleSolver.ReplanAfterInsufficientStock(ctx, solver.ReplanInput{
			UserID: testUserID,
			OriginalLines: []solver.OrderLineInput{
				{ProductID: conflictProductID, Quantity: 1},
				{ProductID: keptProductID, Quantity: 1},
			},
			ConflictProductID: conflictProductID,
			Budget:            10.00,
			MinRating:         4.0,
		})
		require.ErrorIs(t, err, solver.ErrNoSubstituteWithinConstraints)
	})
}

func TestPGCatalogReader_ReviewSummaryFiltersAvoidKeywordsInPG16(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	_, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)

	pgCatalog := tools.NewPGCatalogReader(db)
	couponSvc := orderSvc.NewCouponService(validation.New(), orderRepo.NewCouponRepository(db))
	bundleSolver, err := solver.NewSolver(solver.SolverConfig{MaxBundleLines: 5}, pgCatalog, couponSvc)
	require.NoError(t, err)

	// 1. Real seeded reviews are aggregated into ReviewSummary on GetProductByID and ListProductsByCategory.
	xm5, err := pgCatalog.GetProductByID(ctx, "prod-004")
	require.NoError(t, err)
	assert.Contains(t, xm5.ReviewSummary, "闷耳")

	var narrowShoeID string
	require.NoError(t, db.GetDB().WithContext(ctx).Raw(`
		SELECT r.product_id
		FROM reviews r
		JOIN products p ON p.id = r.product_id
		WHERE p.category_id = 'cat-sports' AND r.deleted_at IS NULL AND r.comment LIKE '%偏窄%'
		ORDER BY r.product_id ASC
		LIMIT 1
	`).Scan(&narrowShoeID).Error)
	require.NotEmpty(t, narrowShoeID)

	narrowShoes, err := pgCatalog.GetProductByID(ctx, narrowShoeID)
	require.NoError(t, err)
	assert.Contains(t, narrowShoes.ReviewSummary, "偏窄")

	elecList, err := pgCatalog.ListProductsByCategory(ctx, "cat-electronics")
	require.NoError(t, err)
	var foundXM5 bool
	for _, p := range elecList {
		if p.ID == "prod-004" {
			foundXM5 = true
			assert.Contains(t, p.ReviewSummary, "闷耳")
		}
	}
	assert.True(t, foundXM5)

	// 2. Soft-deleted reviews must be excluded from ReviewSummary.
	require.NoError(t, db.GetDB().WithContext(ctx).Exec(`
		INSERT INTO reviews (id, user_id, product_id, rating, comment, created_at, updated_at, deleted_at)
		VALUES ('rev-softdel-test', 'user-customer', 'prod-039', 2, '测试软删除避雷词', NOW(), NOW(), NOW())
	`).Error)
	p39, err := pgCatalog.GetProductByID(ctx, "prod-039")
	require.NoError(t, err)
	assert.NotContains(t, p39.ReviewSummary, "测试软删除避雷词")

	// 3. Solver filters out products whose non-deleted reviews match avoid_keywords (reported + sibling cases),
	// while keeping the product selectable when avoid_keywords is empty (counterexample).
	solBlockedXM5, err := bundleSolver.SolveOptimalBundle(ctx, solver.BundleInput{
		UserID: "user-customer",
		Budget: 500,
		Slots: []solver.BundleSlot{
			{SlotName: "elec", CategoryID: "cat-electronics", CandidateProductIDs: []string{"prod-004"}},
		},
		AvoidKeywords: []string{"闷耳"},
	})
	require.ErrorIs(t, err, solver.ErrNoFeasibleBundle)
	assert.Nil(t, solBlockedXM5)

	solBlockedShoes, err := bundleSolver.SolveOptimalBundle(ctx, solver.BundleInput{
		UserID: "user-customer",
		Budget: 500,
		Slots: []solver.BundleSlot{
			{SlotName: "sports", CategoryID: "cat-sports", CandidateProductIDs: []string{narrowShoeID}},
		},
		AvoidKeywords: []string{"偏窄"},
	})
	require.ErrorIs(t, err, solver.ErrNoFeasibleBundle)
	assert.Nil(t, solBlockedShoes)

	solCounterexample, err := bundleSolver.SolveOptimalBundle(ctx, solver.BundleInput{
		UserID: "user-customer",
		Budget: 500,
		Slots: []solver.BundleSlot{
			{SlotName: "elec", CategoryID: "cat-electronics", CandidateProductIDs: []string{"prod-004"}},
		},
	})
	require.NoError(t, err)
	require.Len(t, solCounterexample.Lines, 1)
	assert.Equal(t, "prod-004", solCounterexample.Lines[0].ProductID)

	// 4. ProposePlaceOrderTool also enforces avoid_keywords against real PG16 review_summary.
	sessRepo := agentRepo.NewSessionRepository(db)
	propRepo := agentRepo.NewProposalRepository(db)
	sess := &model.AgentSession{UserID: "user-customer", Role: tools.RoleCustomer, Scene: model.SessionScenePrePurchase}
	require.NoError(t, sessRepo.Create(ctx, sess))

	placeTool := tools.NewProposePlaceOrderTool(config.Schema{}, pgCatalog, couponSvc, propRepo)
	_, err = placeTool.Propose(ctx, tools.ToolContext{
		ActorUserID: "user-customer",
		ActorRole:   tools.RoleCustomer,
		SessionID:   sess.ID,
	}, []byte(`{"lines":[{"product_id":"prod-004","quantity":1}],"avoid_keywords":["闷耳"]}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "keyword constraints")
}
