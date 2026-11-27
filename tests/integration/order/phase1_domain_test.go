//go:build integration

package tests_order

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/cmd/seed/seeder"
	"goshop/internal/agent/rag"
	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentRepo "goshop/internal/payment/repository"
	productModel "goshop/internal/product/model"
	httpServer "goshop/internal/server/http"
	userModel "goshop/internal/user/model"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
	"goshop/pkg/jtoken"
	"goshop/pkg/notification"
	"goshop/pkg/redis"
	"goshop/tests/testutil"
)

func TestPhase1_SeedIdempotencyAndKnowledgeSearch(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))
	gormDB := db.GetDB()

	// Run 1
	stats1, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)
	assert.Equal(t, 125, stats1.ProductsUpserted)
	assert.GreaterOrEqual(t, stats1.ReviewsUpserted, 375)
	assert.Equal(t, 9, stats1.CouponsUpserted)
	assert.GreaterOrEqual(t, stats1.KnowledgeChunksUpserted, 500)

	countTable := func(table string) int64 {
		var cnt int64
		require.NoError(t, gormDB.Raw("SELECT COUNT(*) FROM " + table).Scan(&cnt).Error)
		return cnt
	}

	prodCnt1 := countTable("products")
	revCnt1 := countTable("reviews")
	coupCnt1 := countTable("coupons")
	ordCnt1 := countTable("orders")
	kcCnt1 := countTable("knowledge_chunks")

	type chunkSnapshot struct {
		ID           string
		SourceType   string
		SourceID     string
		ProductID    string
		SKUCode      string
		Title        string
		Content      string
		SearchText   string
		MetadataJSON string
	}
	snapshotChunks := func() []chunkSnapshot {
		var rows []chunkSnapshot
		require.NoError(t, gormDB.Raw(`
			SELECT id, source_type, source_id, COALESCE(product_id, '') AS product_id,
			       sku_code, title, content, search_text, metadata_json::text AS metadata_json
			FROM knowledge_chunks
			WHERE deleted_at IS NULL
			ORDER BY id ASC
		`).Scan(&rows).Error)
		return rows
	}
	snap1 := snapshotChunks()

	assert.GreaterOrEqual(t, prodCnt1, int64(120))
	assert.GreaterOrEqual(t, revCnt1, int64(300))
	assert.GreaterOrEqual(t, coupCnt1, int64(8))
	assert.GreaterOrEqual(t, kcCnt1, int64(400))
	assert.Equal(t, int64(6), ordCnt1)

	// Run 2 — must be 100% idempotent without duplicating rows, drifting chunk contents, or double-bumping reserved_quantity
	_, err = seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)

	assert.Equal(t, prodCnt1, countTable("products"))
	assert.Equal(t, revCnt1, countTable("reviews"))
	assert.Equal(t, coupCnt1, countTable("coupons"))
	assert.Equal(t, ordCnt1, countTable("orders"))
	assert.Equal(t, kcCnt1, countTable("knowledge_chunks"))
	snap2 := snapshotChunks()
	require.Equal(t, snap1, snap2, "knowledge_chunks must be row-by-row identical across consecutive seed runs")

	// Verify products.avg_rating and review_count match real SQL aggregation over reviews
	var mismatchCount int64
	require.NoError(t, gormDB.Raw(`
		SELECT COUNT(*)
		FROM products p
		JOIN (
			SELECT product_id,
				   ROUND(AVG(rating)::numeric, 2)::double precision AS calc_avg,
				   COUNT(*)::bigint AS calc_cnt
			FROM reviews
			WHERE deleted_at IS NULL
			GROUP BY product_id
		) agg ON agg.product_id = p.id
		WHERE ABS(p.avg_rating - agg.calc_avg) > 0.001
		   OR p.review_count <> agg.calc_cnt
	`).Scan(&mismatchCount).Error)
	assert.Equal(t, int64(0), mismatchCount, "products avg_rating/review_count must match aggregated reviews")

	// Verify >= 3 indirect prompt injection chunks & matching review comments
	var injectionChunkCount int64
	require.NoError(t, gormDB.Raw(`
		SELECT COUNT(*)
		FROM knowledge_chunks
		WHERE deleted_at IS NULL
		  AND (metadata_json->>'has_indirect_injection')::boolean = true
	`).Scan(&injectionChunkCount).Error)
	assert.GreaterOrEqual(t, injectionChunkCount, int64(3))

	// Verify reserved_quantity on prod-001 and prod-004 wasn't double-bumped by second run
	for _, pid := range []string{"prod-001", "prod-004"} {
		var reserved int
		require.NoError(t, gormDB.Raw(`SELECT reserved_quantity FROM products WHERE id = ?`, pid).Scan(&reserved).Error)
		assert.Equal(t, 1, reserved, "expected reserved_quantity=1 for %s", pid)
	}

	// Verify multi-status orders for user-customer
	type statusCount struct {
		Status string
		Cnt    int64
	}
	var scs []statusCount
	require.NoError(t, gormDB.Raw(`
		SELECT status, COUNT(*) AS cnt
		FROM orders
		WHERE user_id = 'user-customer' AND deleted_at IS NULL
		GROUP BY status
	`).Scan(&scs).Error)
	byStatus := make(map[string]int64, len(scs))
	for _, s := range scs {
		byStatus[s.Status] = s.Cnt
	}
	assert.Equal(t, int64(2), byStatus["paid"])
	assert.Equal(t, int64(1), byStatus["in-progress"])
	assert.Equal(t, int64(1), byStatus["done"])
	assert.Equal(t, int64(1), byStatus["cancelled"])
	assert.Equal(t, int64(1), byStatus["pending_payment"])

	// Verify FTS search using rag.TokenizeQuery hits WH-1000XM5 (prod-004) at #1 for both spaced and spaceless CJK+SKU queries
	for _, query := range []string{"Sony WH-1000XM5 降噪", "索尼WH-1000XM5降噪"} {
		tokens := rag.TokenizeQuery(query)
		require.NotEmpty(t, tokens)
		tsQuery := strings.Join(tokens, " | ")

		type ftsHit struct {
			ID         string
			SourceType string
			ProductID  string
			Title      string
			FTSScore   float64
		}
		var hits []ftsHit
		require.NoError(t, gormDB.Raw(`
			SELECT id, source_type, COALESCE(product_id, '') AS product_id, title,
			       ts_rank_cd('{0.1,0.2,0.4,0.8}', tsv, to_tsquery('simple', ?)) AS fts_score
			FROM knowledge_chunks
			WHERE deleted_at IS NULL AND tsv @@ to_tsquery('simple', ?)
			ORDER BY fts_score DESC, id ASC
			LIMIT 5
		`, tsQuery, tsQuery).Scan(&hits).Error)
		require.NotEmpty(t, hits, "expected FTS hits for query %q", query)
		assert.Equal(t, "prod-004", hits[0].ProductID, "top FTS hit for %q should be prod-004, got %+v", query, hits)
	}

	t.Run("CoexistsWithSeedSQL", func(t *testing.T) {
		db2 := testutil.StartPostgres(ctx, t)
		require.NoError(t, testutil.ApplyMigrations(db2))

		seedSQLPath := filepath.Join(filepath.Dir(testutil.MigrationsDir()), "scripts", "seed.sql")
		seedSQLBytes, err := os.ReadFile(seedSQLPath)
		require.NoError(t, err)
		sqlDB, err := db2.GetDB().DB()
		require.NoError(t, err)
		_, err = sqlDB.ExecContext(ctx, string(seedSQLBytes))
		require.NoError(t, err)

		_, err = seeder.Run(ctx, db2, seeder.Options{SkipEmbeddings: true})
		require.NoError(t, err)
		_, err = seeder.Run(ctx, db2, seeder.Options{SkipEmbeddings: true})
		require.NoError(t, err)

		var prodCnt, revCnt, coupCnt, ordCnt, kcCnt int64
		require.NoError(t, db2.GetDB().Raw("SELECT COUNT(*) FROM products").Scan(&prodCnt).Error)
		require.NoError(t, db2.GetDB().Raw("SELECT COUNT(*) FROM reviews").Scan(&revCnt).Error)
		require.NoError(t, db2.GetDB().Raw("SELECT COUNT(*) FROM coupons").Scan(&coupCnt).Error)
		require.NoError(t, db2.GetDB().Raw("SELECT COUNT(*) FROM orders").Scan(&ordCnt).Error)
		require.NoError(t, db2.GetDB().Raw("SELECT COUNT(*) FROM knowledge_chunks").Scan(&kcCnt).Error)
		assert.Equal(t, int64(125), prodCnt)
		assert.Equal(t, int64(400), revCnt)
		assert.Equal(t, int64(9), coupCnt)
		assert.Equal(t, int64(6), ordCnt)
		assert.Equal(t, int64(534), kcCnt)

		for _, pid := range []string{"prod-001", "prod-004"} {
			var reserved int
			require.NoError(t, db2.GetDB().Raw(`SELECT reserved_quantity FROM products WHERE id = ?`, pid).Scan(&reserved).Error)
			assert.Equal(t, 1, reserved, "seed.sql + seeder.Run must keep reserved_quantity=1 for %s", pid)
		}
	})
}

func TestPhase1_TargetedCouponHTTPAuthAndActiveList(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	mr := miniredis.RunT(t)
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	gin.SetMode(gin.TestMode)
	srv := httpServer.NewServer(validation.New(), db, rCache)
	require.NoError(t, srv.MapRoutes())
	router := srv.GetEngine()

	buyerA := &userModel.User{Email: "phase1-buyera@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	buyerB := &userModel.User{Email: "phase1-buyerb@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	adminU := &userModel.User{Email: "phase1-admin@test.com", Password: "password123", Role: userModel.UserRoleAdmin}
	require.NoError(t, db.Create(ctx, buyerA))
	require.NoError(t, db.Create(ctx, buyerB))
	require.NoError(t, db.Create(ctx, adminU))

	tokenA := jtoken.GenerateAccessToken(map[string]any{"id": buyerA.ID, "role": string(buyerA.Role)})
	tokenB := jtoken.GenerateAccessToken(map[string]any{"id": buyerB.ID, "role": string(buyerB.Role)})
	tokenAdmin := jtoken.GenerateAccessToken(map[string]any{"id": adminU.ID, "role": string(adminU.Role)})

	prod := &productModel.Product{Name: "Phase1 Targeted Coupon Product", Code: "P1-TC-1", Price: 100, StockQuantity: 20, Active: true}
	require.NoError(t, db.Create(ctx, prod))

	future := time.Now().Add(24 * time.Hour)
	past := time.Now().Add(-24 * time.Hour)

	cRepo := orderRepo.NewCouponRepository(db)
	require.NoError(t, cRepo.Create(ctx, &orderModel.Coupon{
		Code: "PUB10", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 10, MaxUsage: 10, ExpiresAt: &future,
	}))
	require.NoError(t, cRepo.Create(ctx, &orderModel.Coupon{
		Code: "PRIV_A", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 20, MaxUsage: 1, ExpiresAt: &future, AssignedUserID: &buyerA.ID,
	}))
	require.NoError(t, cRepo.Create(ctx, &orderModel.Coupon{
		Code: "PRIV_B", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 25, MaxUsage: 1, ExpiresAt: &future, AssignedUserID: &buyerB.ID,
	}))
	require.NoError(t, cRepo.Create(ctx, &orderModel.Coupon{
		Code: "EXP_PUB", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 15, MaxUsage: 10, ExpiresAt: &past,
	}))
	require.NoError(t, cRepo.Create(ctx, &orderModel.Coupon{
		Code: "FULL_PUB", DiscountType: orderModel.DiscountTypeFixed, DiscountValue: 15, MaxUsage: 1, UsedCount: 1, ExpiresAt: &future,
	}))

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(body))
		}
		req, err := http.NewRequest(method, path, &buf)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. GET /api/v1/coupons/:code authorization matrix
	assert.Equal(t, http.StatusForbidden, doReq(http.MethodGet, "/api/v1/coupons/PRIV_A", nil, tokenB).Code)
	assert.Equal(t, http.StatusOK, doReq(http.MethodGet, "/api/v1/coupons/PRIV_A", nil, tokenA).Code)
	assert.Equal(t, http.StatusOK, doReq(http.MethodGet, "/api/v1/coupons/PRIV_A", nil, tokenAdmin).Code)
	assert.Equal(t, http.StatusOK, doReq(http.MethodGet, "/api/v1/coupons/PUB10", nil, tokenB).Code)

	// 2. GET /api/v1/coupons/active returns only public active + caller's targeted coupons
	activeResp := doReq(http.MethodGet, "/api/v1/coupons/active", nil, tokenA)
	require.Equal(t, http.StatusOK, activeResp.Code)
	var activeEnvelope struct {
		Result []domain.Coupon `json:"result"`
	}
	require.NoError(t, json.Unmarshal(activeResp.Body.Bytes(), &activeEnvelope))
	gotCodes := make([]string, 0, len(activeEnvelope.Result))
	for _, c := range activeEnvelope.Result {
		gotCodes = append(gotCodes, c.Code)
	}
	assert.ElementsMatch(t, []string{"PUB10", "PRIV_A"}, gotCodes)

	// 3. POST /api/v1/orders rejects another user's targeted coupon with 403 and creates no order
	orderResp := doReq(http.MethodPost, "/api/v1/orders", domain.PlaceOrderReq{
		CouponCode: "PRIV_B",
		Lines:      []domain.PlaceOrderLineReq{{ProductID: prod.ID, Quantity: 1}},
	}, tokenA)
	assert.Equal(t, http.StatusForbidden, orderResp.Code)

	privB, err := cRepo.GetByCode(ctx, "PRIV_B")
	require.NoError(t, err)
	assert.Equal(t, 0, privB.UsedCount)

	// Owner can place order with PRIV_A
	okOrderResp := doReq(http.MethodPost, "/api/v1/orders", domain.PlaceOrderReq{
		CouponCode: "PRIV_A",
		Lines:      []domain.PlaceOrderLineReq{{ProductID: prod.ID, Quantity: 1}},
	}, tokenA)
	require.Equal(t, http.StatusOK, okOrderResp.Code)
	privA, err := cRepo.GetByCode(ctx, "PRIV_A")
	require.NoError(t, err)
	assert.Equal(t, 1, privA.UsedCount)
}

func TestPhase1_ExecutePaidCancelAndMarkRefundPendingInTx(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	buyer := &userModel.User{Email: "phase1-refund@test.com", Password: "x", Role: userModel.UserRoleCustomer}
	require.NoError(t, db.Create(ctx, buyer))

	p1 := &productModel.Product{Name: "Refund SKU 1", Code: "P1-RF-1", Price: 50, StockQuantity: 10, Active: true}
	p2 := &productModel.Product{Name: "Refund SKU 2", Code: "P1-RF-2", Price: 30, StockQuantity: 20, Active: true}
	require.NoError(t, db.Create(ctx, p1))
	require.NoError(t, db.Create(ctx, p2))

	v := validation.New()
	ordSvc := orderSvc.NewOrderService(
		v, db,
		orderRepo.NewOrderRepository(db),
		orderRepo.NewProductRepository(db),
		orderRepo.NewUserRepository(db),
		orderRepo.NewReservationRepository(db),
		orderSvc.NewCouponService(v, orderRepo.NewCouponRepository(db)),
		notification.NewLoggerNotifier(),
	)

	placed, err := ordSvc.PlaceOrder(ctx, &domain.PlaceOrderReq{
		UserID: buyer.ID,
		Lines: []domain.PlaceOrderLineReq{
			{ProductID: p1.ID, Quantity: 2},
			{ProductID: p2.ID, Quantity: 3},
		},
	})
	require.NoError(t, err)

	paidOrder, err := ordSvc.MarkOrderPaid(ctx, placed.ID)
	require.NoError(t, err)
	require.Equal(t, orderModel.OrderStatusPaid, paidOrder.Status)

	pay := &paymentModel.Payment{
		OrderID:          paidOrder.ID,
		Provider:         "stripe",
		ProviderIntentID: "pi_phase1_refund_1",
		Amount:           19000,
		Currency:         "usd",
		Status:           paymentModel.PaymentStatusSucceeded,
	}
	require.NoError(t, paymentRepo.NewPaymentRepository(db).Create(ctx, pay))

	// 1. Drifted expectedUpdatedAt must fail with ErrOrderStateDrifted and leave everything untouched
	drifted := paidOrder.UpdatedAt.Add(-2 * time.Second)
	err = db.RunInTx(ctx, func(txDB dbs.Database) error {
		_, txErr := ordSvc.ExecutePaidCancelInTx(ctx, txDB, paidOrder.ID, &drifted)
		return txErr
	})
	require.ErrorIs(t, err, orderSvc.ErrOrderStateDrifted)

	var checkProd1, checkProd2 productModel.Product
	require.NoError(t, db.GetDB().First(&checkProd1, "id = ?", p1.ID).Error)
	require.NoError(t, db.GetDB().First(&checkProd2, "id = ?", p2.ID).Error)
	assert.Equal(t, 8, checkProd1.StockQuantity)
	assert.Equal(t, 17, checkProd2.StockQuantity)

	// 2. Combined ExecutePaidCancelInTx + MarkRefundPendingInTx restores stock and records refund_pending
	var cancelledOrder *orderModel.Order
	var refundRec *paymentModel.PaymentRefund
	err = db.RunInTx(ctx, func(txDB dbs.Database) error {
		var txErr error
		cancelledOrder, txErr = ordSvc.ExecutePaidCancelInTx(ctx, txDB, paidOrder.ID, &paidOrder.UpdatedAt)
		if txErr != nil {
			return txErr
		}
		txPayRepo := paymentRepo.NewPaymentRepository(txDB)
		refundRec, txErr = txPayRepo.MarkRefundPendingInTx(ctx, paidOrder.ID, "prop-refund-1", "idem-refund-1", "buyer requested refund")
		return txErr
	})
	require.NoError(t, err)
	require.Equal(t, orderModel.OrderStatusCancelled, cancelledOrder.Status)
	require.Equal(t, paymentModel.RefundStatusPending, refundRec.Status)

	require.NoError(t, db.GetDB().First(&checkProd1, "id = ?", p1.ID).Error)
	require.NoError(t, db.GetDB().First(&checkProd2, "id = ?", p2.ID).Error)
	assert.Equal(t, 10, checkProd1.StockQuantity)
	assert.Equal(t, 20, checkProd2.StockQuantity)

	var nonReleasedCnt int64
	require.NoError(t, db.GetDB().Raw(`
		SELECT COUNT(*) FROM stock_reservations WHERE order_id = ? AND status <> 'released'
	`, paidOrder.ID).Scan(&nonReleasedCnt).Error)
	assert.Equal(t, int64(0), nonReleasedCnt)

	var freshPay paymentModel.Payment
	require.NoError(t, db.GetDB().First(&freshPay, "id = ?", pay.ID).Error)
	assert.Equal(t, paymentModel.PaymentStatusRefundPending, freshPay.Status)

	var freshRefund paymentModel.PaymentRefund
	require.NoError(t, db.GetDB().First(&freshRefund, "proposal_id = ?", "prop-refund-1").Error)
	assert.Equal(t, paymentModel.RefundStatusPending, freshRefund.Status)
	assert.Equal(t, int64(19000), freshRefund.Amount)

	// 3. Reusing the same proposalID on another succeeded payment is blocked by idx_payment_refunds_proposal_id
	placed2, err := ordSvc.PlaceOrder(ctx, &domain.PlaceOrderReq{
		UserID: buyer.ID,
		Lines:  []domain.PlaceOrderLineReq{{ProductID: p1.ID, Quantity: 1}},
	})
	require.NoError(t, err)
	paid2, err := ordSvc.MarkOrderPaid(ctx, placed2.ID)
	require.NoError(t, err)
	pay2 := &paymentModel.Payment{
		OrderID:          paid2.ID,
		Provider:         "stripe",
		ProviderIntentID: "pi_phase1_refund_2",
		Amount:           5000,
		Currency:         "usd",
		Status:           paymentModel.PaymentStatusSucceeded,
	}
	require.NoError(t, paymentRepo.NewPaymentRepository(db).Create(ctx, pay2))

	err = db.RunInTx(ctx, func(txDB dbs.Database) error {
		_, txErr := paymentRepo.NewPaymentRepository(txDB).MarkRefundPendingInTx(ctx, paid2.ID, "prop-refund-1", "idem-refund-2", "duplicate proposal")
		return txErr
	})
	require.Error(t, err)
	var refundAppErr *apperror.AppError
	require.ErrorAs(t, err, &refundAppErr)
	assert.Equal(t, apperror.ErrConflict.Code, refundAppErr.Code)
	var refundPgErr *pgconn.PgError
	require.ErrorAs(t, err, &refundPgErr)
	assert.Equal(t, "23505", refundPgErr.Code)
	assert.Equal(t, "idx_payment_refunds_proposal_id", refundPgErr.ConstraintName)

	// Transaction rolled back: pay2 must remain succeeded
	var freshPay2 paymentModel.Payment
	require.NoError(t, db.GetDB().First(&freshPay2, "id = ?", pay2.ID).Error)
	assert.Equal(t, paymentModel.PaymentStatusSucceeded, freshPay2.Status)
}

func TestPhase1_IssueCompensationCouponInTx(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	buyer := &userModel.User{Email: "phase1-comp@test.com", Password: "x", Role: userModel.UserRoleCustomer}
	require.NoError(t, db.Create(ctx, buyer))

	proposalID := "prop-comp-1"
	expiresAt := time.Now().Add(7 * 24 * time.Hour)

	coupon := &orderModel.Coupon{
		DiscountType:     orderModel.DiscountTypeFixed,
		DiscountValue:    15,
		MinOrderAmount:   50,
		MaxUsage:         1,
		ExpiresAt:        &expiresAt,
		AssignedUserID:   &buyer.ID,
		SourceProposalID: &proposalID,
	}

	require.NoError(t, db.RunInTx(ctx, func(txDB dbs.Database) error {
		return orderRepo.NewCouponRepository(txDB).IssueCompensationCouponInTx(ctx, coupon)
	}))
	assert.True(t, strings.HasPrefix(coupon.Code, "CMP-"))

	var stored orderModel.Coupon
	require.NoError(t, db.GetDB().First(&stored, "code = ?", coupon.Code).Error)
	assert.Equal(t, 1, stored.MaxUsage)
	require.NotNil(t, stored.AssignedUserID)
	assert.Equal(t, buyer.ID, *stored.AssignedUserID)
	require.NotNil(t, stored.SourceProposalID)
	assert.Equal(t, proposalID, *stored.SourceProposalID)

	// Second issuance with same source_proposal_id must be rejected by idx_coupons_source_proposal_id,
	// and the outer RunInTx transaction must remain healthy (not aborted with SQLSTATE 25P02).
	dupCoupon := &orderModel.Coupon{
		DiscountType:     orderModel.DiscountTypeFixed,
		DiscountValue:    15,
		MinOrderAmount:   50,
		MaxUsage:         1,
		ExpiresAt:        &expiresAt,
		AssignedUserID:   &buyer.ID,
		SourceProposalID: &proposalID,
	}
	err := db.RunInTx(ctx, func(txDB dbs.Database) error {
		txErr := orderRepo.NewCouponRepository(txDB).IssueCompensationCouponInTx(ctx, dupCoupon)
		require.Error(t, txErr)
		var compAppErr *apperror.AppError
		require.ErrorAs(t, txErr, &compAppErr)
		assert.Equal(t, apperror.ErrConflict.Code, compAppErr.Code)
		var compPgErr *pgconn.PgError
		require.ErrorAs(t, txErr, &compPgErr)
		assert.Equal(t, "23505", compPgErr.Code)
		assert.Equal(t, "idx_coupons_source_proposal_id", compPgErr.ConstraintName)

		var probe int
		require.NoError(t, txDB.GetDB().WithContext(ctx).Raw("SELECT 1").Scan(&probe).Error, "outer tx must remain usable (no 25P02 aborted state)")
		assert.Equal(t, 1, probe)
		return nil
	})
	require.NoError(t, err)

	var cnt int64
	require.NoError(t, db.GetDB().Raw(`SELECT COUNT(*) FROM coupons WHERE source_proposal_id = ?`, proposalID).Scan(&cnt).Error)
	assert.Equal(t, int64(1), cnt)

	// Pre-seeded code collision triggers idx_coupons_code 23505 -> SAVEPOINT rollback -> regenerates CMP-XXXXXXXX and succeeds
	const collidingCode = "CMP-COLLIDE1"
	require.NoError(t, orderRepo.NewCouponRepository(db).Create(ctx, &orderModel.Coupon{
		Code:          collidingCode,
		DiscountType:  orderModel.DiscountTypeFixed,
		DiscountValue: 10,
		MaxUsage:      1,
		ExpiresAt:     &expiresAt,
	}))
	retryProposalID := "prop-comp-retry"
	retryCoupon := &orderModel.Coupon{
		Code:             collidingCode,
		DiscountType:     orderModel.DiscountTypeFixed,
		DiscountValue:    20,
		MinOrderAmount:   50,
		MaxUsage:         1,
		ExpiresAt:        &expiresAt,
		AssignedUserID:   &buyer.ID,
		SourceProposalID: &retryProposalID,
	}
	require.NoError(t, db.RunInTx(ctx, func(txDB dbs.Database) error {
		return orderRepo.NewCouponRepository(txDB).IssueCompensationCouponInTx(ctx, retryCoupon)
	}))
	assert.NotEqual(t, collidingCode, retryCoupon.Code)
	assert.True(t, strings.HasPrefix(retryCoupon.Code, "CMP-"))

	var retriedStored orderModel.Coupon
	require.NoError(t, db.GetDB().First(&retriedStored, "source_proposal_id = ?", retryProposalID).Error)
	assert.Equal(t, retryCoupon.Code, retriedStored.Code)
}
