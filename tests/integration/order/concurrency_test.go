//go:build integration

package tests_order

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/require"

	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	productModel "goshop/internal/product/model"
	userModel "goshop/internal/user/model"
	"goshop/pkg/apperror"
	"goshop/pkg/notification"
	"goshop/tests/testutil"
)

func buildOrderServiceForTest(t *testing.T, ctx context.Context) (orderSvc.OrderService, *userModel.User, *productModel.Product, *productModel.Product) {
	t.Helper()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	u := &userModel.User{Email: "race-buyer@test.com", Password: "x", Role: "customer"}
	require.NoError(t, db.Create(ctx, u))
	p1 := &productModel.Product{Name: "p-race-1", Code: "PR-1", Price: 10, StockQuantity: 50, Active: true}
	p2 := &productModel.Product{Name: "p-race-2", Code: "PR-2", Price: 20, StockQuantity: 50, Active: true}
	require.NoError(t, db.Create(ctx, p1))
	require.NoError(t, db.Create(ctx, p2))

	v := validation.New()
	svc := orderSvc.NewOrderService(
		v, db,
		orderRepo.NewOrderRepository(db),
		orderRepo.NewProductRepository(db),
		orderRepo.NewUserRepository(db),
		orderRepo.NewReservationRepository(db),
		orderSvc.NewCouponService(v, orderRepo.NewCouponRepository(db)),
		notification.NewLoggerNotifier(),
	)
	return svc, u, p1, p2
}

// TestMarkOrderPaid_DoesNotOverwriteCancelled_Race verifies that concurrent CancelOrder and
// MarkOrderPaid cannot leave a cancelled order marked paid with zero stock deducted.
func TestMarkOrderPaid_DoesNotOverwriteCancelled_Race(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	u := &userModel.User{Email: "race-buyer@test.com", Password: "x", Role: "customer"}
	require.NoError(t, db.Create(ctx, u))
	p := &productModel.Product{Name: "race-item", Code: "RI-1", Price: 15, StockQuantity: 10, Active: true}
	require.NoError(t, db.Create(ctx, p))

	v := validation.New()
	svc := orderSvc.NewOrderService(
		v, db,
		orderRepo.NewOrderRepository(db),
		orderRepo.NewProductRepository(db),
		orderRepo.NewUserRepository(db),
		orderRepo.NewReservationRepository(db),
		orderSvc.NewCouponService(v, orderRepo.NewCouponRepository(db)),
		notification.NewLoggerNotifier(),
	)

	placed, err := svc.PlaceOrder(ctx, &domain.PlaceOrderReq{
		UserID: u.ID,
		Lines:  []domain.PlaceOrderLineReq{{ProductID: p.ID, Quantity: 2}},
	})
	require.NoError(t, err)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var cancelErr, paidErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, cancelErr = svc.CancelOrder(ctx, placed.ID, u.ID)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, paidErr = svc.MarkOrderPaid(ctx, placed.ID)
	}()
	close(start)
	wg.Wait()

	// Exactly one of CancelOrder or MarkOrderPaid must win; the loser must return ErrInvalidStatus.
	require.True(t, (cancelErr == nil) != (paidErr == nil), "expected exactly one winner: cancelErr=%v paidErr=%v", cancelErr, paidErr)

	var freshOrder orderModel.Order
	require.NoError(t, db.GetDB().First(&freshOrder, "id = ?", placed.ID).Error)
	var freshProd productModel.Product
	require.NoError(t, db.GetDB().First(&freshProd, "id = ?", p.ID).Error)

	if freshOrder.Status == orderModel.OrderStatusCancelled {
		require.Equal(t, 10, freshProd.StockQuantity)
		require.Equal(t, 0, freshProd.ReservedQuantity)
		// A late MarkOrderPaid retry must be rejected and never flip cancelled -> paid.
		_, retryErr := svc.MarkOrderPaid(ctx, placed.ID)
		require.ErrorIs(t, retryErr, apperror.ErrInvalidStatus)
		require.NoError(t, db.GetDB().First(&freshOrder, "id = ?", placed.ID).Error)
		require.Equal(t, orderModel.OrderStatusCancelled, freshOrder.Status)
	} else {
		require.Equal(t, orderModel.OrderStatusPaid, freshOrder.Status)
		require.Equal(t, 8, freshProd.StockQuantity)
		require.Equal(t, 0, freshProd.ReservedQuantity)
	}
}

// TestPlaceOrder_CouponMaxUsageConcurrency verifies the atomic IncrUsedCount guard under concurrent PlaceOrder calls.
func TestPlaceOrder_CouponMaxUsageConcurrency(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	p := &productModel.Product{Name: "coupon-item", Code: "CI-1", Price: 20, StockQuantity: 100, Active: true}
	require.NoError(t, db.Create(ctx, p))

	cRepo := orderRepo.NewCouponRepository(db)
	coupon := &orderModel.Coupon{
		Code:          "ONLYONE",
		DiscountType:  orderModel.DiscountTypeFixed,
		DiscountValue: 5,
		MaxUsage:      1,
	}
	require.NoError(t, cRepo.Create(ctx, coupon))

	const racers = 10
	users := make([]*userModel.User, racers)
	for i := 0; i < racers; i++ {
		users[i] = &userModel.User{Email: fmt.Sprintf("racer-%d@test.com", i), Password: "x", Role: "customer"}
		require.NoError(t, db.Create(ctx, users[i]))
	}

	v := validation.New()
	svc := orderSvc.NewOrderService(
		v, db,
		orderRepo.NewOrderRepository(db),
		orderRepo.NewProductRepository(db),
		orderRepo.NewUserRepository(db),
		orderRepo.NewReservationRepository(db),
		orderSvc.NewCouponService(v, cRepo),
		notification.NewLoggerNotifier(),
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount, maxUsageCount atomic.Int64
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(uid string) {
			defer wg.Done()
			<-start
			_, err := svc.PlaceOrder(ctx, &domain.PlaceOrderReq{
				UserID:     uid,
				CouponCode: "ONLYONE",
				Lines:      []domain.PlaceOrderLineReq{{ProductID: p.ID, Quantity: 1}},
			})
			switch {
			case err == nil:
				okCount.Add(1)
			case errors.Is(err, apperror.ErrCouponMaxUsage):
				maxUsageCount.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(users[i].ID)
	}
	close(start)
	wg.Wait()

	require.EqualValues(t, 1, okCount.Load())
	require.EqualValues(t, racers-1, maxUsageCount.Load())

	var freshCoupon orderModel.Coupon
	require.NoError(t, db.GetDB().First(&freshCoupon, "id = ?", coupon.ID).Error)
	require.Equal(t, 1, freshCoupon.UsedCount)

	var freshProd productModel.Product
	require.NoError(t, db.GetDB().First(&freshProd, "id = ?", p.ID).Error)
	require.Equal(t, 1, freshProd.ReservedQuantity, "rolled-back orders must not leak reserved stock")
}

// TestPlaceOrder_SortedProductLocking_NoDeadlock places multi-line orders with opposite product orders concurrently.
func TestPlaceOrder_SortedProductLocking_NoDeadlock(t *testing.T) {
	ctx := context.Background()
	svc, u, p1, p2 := buildOrderServiceForTest(t, ctx)

	const workers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			lines := []domain.PlaceOrderLineReq{
				{ProductID: p1.ID, Quantity: 1},
				{ProductID: p2.ID, Quantity: 1},
			}
			if idx%2 == 1 {
				lines[0], lines[1] = lines[1], lines[0]
			}
			_, err := svc.PlaceOrder(ctx, &domain.PlaceOrderReq{UserID: u.ID, Lines: lines})
			require.NoError(t, err)
		}(i)
	}
	close(start)
	wg.Wait()
}
