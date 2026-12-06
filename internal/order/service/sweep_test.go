package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderMocks "goshop/internal/order/repository/mocks"
	serviceMocks "goshop/internal/order/service/mocks"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
	dbsMocks "goshop/pkg/dbs/mocks"
	notifMocks "goshop/pkg/notification/mocks"
)

type sweepFixture struct {
	svc         OrderService
	db          *dbsMocks.Database
	repo        *orderMocks.OrderRepository
	productRepo *orderMocks.ProductRepository
	userRepo    *orderMocks.UserRepository
	reservRepo  *orderMocks.ReservationRepository
	notifier    *notifMocks.Notifier
}

func newSweepFixture(t *testing.T) *sweepFixture {
	db := dbsMocks.NewDatabase(t)
	repo := orderMocks.NewOrderRepository(t)
	productRepo := orderMocks.NewProductRepository(t)
	userRepo := orderMocks.NewUserRepository(t)
	reservRepo := orderMocks.NewReservationRepository(t)
	couponSvc := serviceMocks.NewCouponService(t)
	notifier := notifMocks.NewNotifier(t)
	db.On("RunInTx", mock.Anything, mock.Anything).
		Return(func(_ context.Context, fn func(dbs.Database) error) error { return fn(db) }).Maybe()
	svc := NewOrderService(validation.New(), db, repo, productRepo, userRepo, reservRepo, couponSvc, notifier)
	return &sweepFixture{svc, db, repo, productRepo, userRepo, reservRepo, notifier}
}

func TestSweep_EmptyBatchReturnsZero(t *testing.T) {
	f := newSweepFixture(t)
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(nil, nil).Once()
	n, err := f.svc.SweepExpiredReservations(context.Background(), 0)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSweep_FindExpiredError(t *testing.T) {
	f := newSweepFixture(t)
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 50).Return(nil, errors.New("db")).Once()
	_, err := f.svc.SweepExpiredReservations(context.Background(), 50)
	require.Error(t, err)
}

func TestSweep_HappyPathReleasesAndCancels(t *testing.T) {
	f := newSweepFixture(t)
	first := &model.StockReservation{ID: "r1", OrderID: "o1", ProductID: "p1", Quantity: 1}
	second := &model.StockReservation{ID: "r2", OrderID: "o1", ProductID: "p2", Quantity: 3}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 1).Return([]*model.StockReservation{first}, nil).Once()
	f.reservRepo.On("FindActiveByOrderID", mock.Anything, "o1").Return([]*model.StockReservation{second, first}, nil).Once()
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPendingPayment, UserID: "u1"}, nil).Once()
	f.repo.On("GetOrderByID", mock.Anything, "o1", false).
		Return(&model.Order{ID: "o1", Status: model.OrderStatusCancelled, UserID: "u1"}, nil).Maybe()
	f.productRepo.On("ReleaseReservation", mock.Anything, "p1", 1).Return(nil).Once()
	f.productRepo.On("ReleaseReservation", mock.Anything, "p2", 3).Return(nil).Once()
	f.reservRepo.On("UpdateStatus", mock.Anything, []string{"r1", "r2"}, model.ReservationStatusReleased).Return(nil).Once()
	f.repo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Once()
	// Notify goroutine
	f.userRepo.On("GetUserByID", mock.Anything, "u1").Return(nil, nil).Maybe()

	n, err := f.svc.SweepExpiredReservations(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	time.Sleep(20 * time.Millisecond)
}

func TestSweep_PaymentFailedReleasesAndCancels(t *testing.T) {
	f := newSweepFixture(t)
	expired := []*model.StockReservation{
		{ID: "r1", OrderID: "o1", ProductID: "p1", Quantity: 2},
	}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(expired, nil).Once()
	f.reservRepo.On("FindActiveByOrderID", mock.Anything, "o1").Return(expired, nil).Once()
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPaymentFailed, UserID: "u1"}, nil).Once()
	f.repo.On("GetOrderByID", mock.Anything, "o1", false).
		Return(&model.Order{ID: "o1", Status: model.OrderStatusCancelled, UserID: "u1"}, nil).Maybe()
	f.productRepo.On("ReleaseReservation", mock.Anything, "p1", 2).Return(nil).Once()
	f.reservRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).Return(nil).Once()
	f.repo.On("UpdateOrder", mock.Anything, mock.MatchedBy(func(o *model.Order) bool {
		return o.Status == model.OrderStatusCancelled
	})).Return(nil).Once()
	f.userRepo.On("GetUserByID", mock.Anything, "u1").Return(nil, nil).Maybe()

	n, err := f.svc.SweepExpiredReservations(context.Background(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	time.Sleep(20 * time.Millisecond)
}

func TestSweep_SkipsNonPendingOrder(t *testing.T) {
	f := newSweepFixture(t)
	expired := []*model.StockReservation{
		{ID: "r1", OrderID: "o1", ProductID: "p1", Quantity: 1},
	}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(expired, nil).Once()
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPaid, UserID: "u1"}, nil).Once()
	f.repo.On("GetOrderByID", mock.Anything, "o1", false).
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPaid, UserID: "u1"}, nil).Maybe()
	f.userRepo.On("GetUserByID", mock.Anything, "u1").Return(nil, nil).Maybe()

	n, err := f.svc.SweepExpiredReservations(context.Background(), 100)
	require.NoError(t, err)
	require.Zero(t, n)
	time.Sleep(20 * time.Millisecond)
}

func TestAdminStatusUpdate_RejectsPaymentAndPaidCancellation(t *testing.T) {
	for _, status := range []model.OrderStatus{model.OrderStatusPaid, model.OrderStatusCancelled, model.OrderStatusPaymentFailed} {
		t.Run(string(status), func(t *testing.T) {
			f := newSweepFixture(t)
			if status == model.OrderStatusCancelled {
				f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
					Return(&model.Order{ID: "o1", UserID: "u1", Status: model.OrderStatusPaid}, nil).Once()
			}

			order, err := f.svc.UpdateOrderStatus(context.Background(), "o1", status)
			require.ErrorIs(t, err, apperror.ErrInvalidStatus)
			require.Nil(t, order)
			f.repo.AssertNotCalled(t, "UpdateOrder", mock.Anything, mock.Anything)
		})
	}
}

func TestSweep_TxErrorIsLoggedNotReturned(t *testing.T) {
	f := newSweepFixture(t)
	expired := []*model.StockReservation{
		{ID: "r1", OrderID: "o1", ProductID: "p1", Quantity: 1},
	}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(expired, nil).Once()
	f.reservRepo.On("FindActiveByOrderID", mock.Anything, "o1").Return(expired, nil).Once()
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPendingPayment}, nil).Once()
	f.productRepo.On("ReleaseReservation", mock.Anything, "p1", 1).Return(errors.New("locked")).Once()

	n, err := f.svc.SweepExpiredReservations(context.Background(), 100)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSweep_OrphanedReservation_StillReleasesAndDoesNotError(t *testing.T) {
	f := newSweepFixture(t)
	expired := []*model.StockReservation{
		{ID: "r1", OrderID: "ghost", ProductID: "p1", Quantity: 2},
	}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(expired, nil).Once()
	// Order row is missing — GetOrderByIDForUpdate returns ErrRecordNotFound.
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "ghost").Return(nil, gorm.ErrRecordNotFound).Once()
	f.reservRepo.On("FindActiveByOrderID", mock.Anything, "ghost").Return(expired, nil).Once()
	// Sweeper should still release the held stock and mark the reservation released.
	f.productRepo.On("ReleaseReservation", mock.Anything, "p1", 2).Return(nil).Once()
	f.reservRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).Return(nil).Once()
	// And NOT call UpdateOrder, since there is no order row to update.

	n, err := f.svc.SweepExpiredReservations(context.Background(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	time.Sleep(20 * time.Millisecond)
}

func TestSweep_ReservationAlreadyReleased_IsTolerated(t *testing.T) {
	f := newSweepFixture(t)
	expired := []*model.StockReservation{
		{ID: "r1", OrderID: "o1", ProductID: "p1", Quantity: 1},
	}
	f.reservRepo.On("FindExpired", mock.Anything, mock.Anything, 100).Return(expired, nil).Once()
	f.reservRepo.On("FindActiveByOrderID", mock.Anything, "o1").Return(expired, nil).Once()
	f.repo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
		Return(&model.Order{ID: "o1", Status: model.OrderStatusPendingPayment, UserID: "u1"}, nil).Once()
	f.repo.On("GetOrderByID", mock.Anything, "o1", false).
		Return(&model.Order{ID: "o1", Status: model.OrderStatusCancelled, UserID: "u1"}, nil).Maybe()
	// The product's counter is already drained (drift). Sweeper should still
	// mark the reservation released and cancel the order.
	f.productRepo.On("ReleaseReservation", mock.Anything, "p1", 1).
		Return(orderRepo.ErrReservationAlreadyReleased).Once()
	f.reservRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).Return(nil).Once()
	f.repo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Once()
	f.userRepo.On("GetUserByID", mock.Anything, "u1").Return(nil, nil).Maybe()

	n, err := f.svc.SweepExpiredReservations(context.Background(), 100)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	time.Sleep(20 * time.Millisecond)
}

func TestInsufficientStockErrorMessage(t *testing.T) {
	e := &InsufficientStockError{ProductID: "p1", Requested: 5}
	require.Contains(t, e.Error(), "p1")
	require.Contains(t, e.Error(), "5")
}
