package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"gorm.io/gorm"

	"goshop/internal/order/domain"
	"goshop/internal/order/model"
	orderMocks "goshop/internal/order/repository/mocks"
	serviceMocks "goshop/internal/order/service/mocks"
	"goshop/pkg/apperror"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	dbsMocks "goshop/pkg/dbs/mocks"
	notifMocks "goshop/pkg/notification/mocks"
	"goshop/pkg/paging"
)

type OrderServiceTestSuite struct {
	suite.Suite
	mockDB              *dbsMocks.Database
	mockRepo            *orderMocks.OrderRepository
	mockProductRepo     *orderMocks.ProductRepository
	mockUserRepo        *orderMocks.UserRepository
	mockReservationRepo *orderMocks.ReservationRepository
	mockCouponSvc       *serviceMocks.CouponService
	mockNotifier        *notifMocks.Notifier
	service             OrderService
}

func init() {
	logger.Initialize(config.ProductionEnv)
}

func (suite *OrderServiceTestSuite) SetupTest() {
	validator := validation.New()
	suite.mockDB = dbsMocks.NewDatabase(suite.T())
	suite.mockRepo = orderMocks.NewOrderRepository(suite.T())
	suite.mockProductRepo = orderMocks.NewProductRepository(suite.T())
	suite.mockUserRepo = orderMocks.NewUserRepository(suite.T())
	suite.mockReservationRepo = orderMocks.NewReservationRepository(suite.T())
	suite.mockCouponSvc = serviceMocks.NewCouponService(suite.T())
	suite.mockNotifier = notifMocks.NewNotifier(suite.T())
	// RunInTx is a thin pass-through in tests — invoke the function with mockDB and surface its error.
	suite.mockDB.On("RunInTx", mock.Anything, mock.Anything).
		Return(func(ctx context.Context, fn func(dbs.Database) error) error { return fn(suite.mockDB) }).Maybe()
	suite.service = NewOrderService(
		validator,
		suite.mockDB,
		suite.mockRepo,
		suite.mockProductRepo,
		suite.mockUserRepo,
		suite.mockReservationRepo,
		suite.mockCouponSvc,
		suite.mockNotifier,
	)
}

func TestOrderServiceTestSuite(t *testing.T) {
	suite.Run(t, new(OrderServiceTestSuite))
}

func (suite *OrderServiceTestSuite) TestGetOrderByID() {
	tests := []struct {
		name    string
		setup   func()
		wantErr bool
	}{
		{
			name: "Success",
			setup: func() {
				suite.mockRepo.On("GetOrderByID", mock.Anything, "orderID", true).
					Return(&model.Order{UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusInProgress}, nil).Times(1)
			},
		},
		{
			name: "Not found",
			setup: func() {
				suite.mockRepo.On("GetOrderByID", mock.Anything, "orderID", true).
					Return(nil, errors.New("error")).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			order, err := suite.service.GetOrderByID(context.Background(), "orderID")
			if tc.wantErr {
				suite.Nil(order)
				suite.NotNil(err)
			} else {
				suite.NotNil(order)
				suite.Equal("userID", order.UserID)
				suite.Equal(111.1, order.TotalPrice)
				suite.Nil(err)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestGetMyOrders() {
	tests := []struct {
		name    string
		setup   func()
		wantErr bool
	}{
		{
			name: "Success",
			setup: func() {
				suite.mockRepo.On("GetMyOrders", mock.Anything, mock.Anything).
					Return([]*model.Order{{UserID: "userID", TotalPrice: 111.2, Status: model.OrderStatusNew}},
						&paging.Pagination{Total: 1, CurrentPage: 1, Limit: 10}, nil).Times(1)
			},
		},
		{
			name: "Fail",
			setup: func() {
				suite.mockRepo.On("GetMyOrders", mock.Anything, mock.Anything).
					Return(nil, nil, errors.New("error")).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			req := &domain.ListOrderReq{Status: "new"}
			orders, pagination, err := suite.service.GetMyOrders(context.Background(), req)
			if tc.wantErr {
				suite.Nil(orders)
				suite.Nil(pagination)
				suite.NotNil(err)
			} else {
				suite.NotNil(orders)
				suite.Equal(1, len(orders))
				suite.NotNil(pagination)
				suite.Nil(err)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestPlaceOrder() {
	const address = "Chen, 555-0101\n12 Main St, Seattle, US"
	const note = "Leave at reception"
	quote, budget := 20.0, 25.0
	staleQuote, insufficientBudget := 19.0, 18.0
	// happyPath wires the common mocks for a successful PlaceOrder for one productID×qty=2 line.
	happyPath := func(couponCode string, discount float64) {
		suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
			Return(&model.Product{Name: "product", Price: 10.0}, nil).Times(1)
		suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, couponCode, discount).
			Return(&model.Order{ID: "orderID", UserID: "userID", Lines: []*model.OrderLine{{ProductID: "productID", Quantity: 2}}}, nil).Times(1)
		suite.mockRepo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Times(1)
		suite.mockProductRepo.On("ReserveStock", mock.Anything, "productID", 2).Return(nil).Times(1)
		suite.mockReservationRepo.On("CreateMany", mock.Anything, mock.Anything).Return(nil).Times(1)
		suite.mockUserRepo.On("GetUserByID", mock.Anything, "userID").
			Return(&model.User{ID: "userID", Email: "user@test.com"}, nil).Maybe()
		suite.mockNotifier.On("SendOrderPlaced", mock.Anything, mock.Anything, "user@test.com").Return(nil).Maybe()
	}

	tests := []struct {
		name          string
		req           *domain.PlaceOrderReq
		setup         func()
		wantErr       bool
		sleep         bool
		expectedError error
	}{
		{
			name: "Success",
			req: &domain.PlaceOrderReq{
				UserID: "userID", ShippingAddress: address, Note: note,
				ExpectedFinalPrice: &quote, MaxFinalPrice: &budget,
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() { happyPath("", 0) },
		},
		{
			name: "Stale quote",
			req: &domain.PlaceOrderReq{UserID: "userID", ExpectedFinalPrice: &staleQuote, MaxFinalPrice: &budget,
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}}},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").Return(&model.Product{Price: 10}, nil).Once()
			},
			wantErr: true, expectedError: ErrQuoteChanged,
		},
		{
			name: "Quote exceeds the budget",
			req: &domain.PlaceOrderReq{UserID: "userID", ExpectedFinalPrice: &quote, MaxFinalPrice: &insufficientBudget,
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}}},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").Return(&model.Product{Price: 10}, nil).Once()
			},
			wantErr: true, expectedError: ErrQuoteChanged,
		},
		{
			name: "GetProductByID fail",
			req: &domain.PlaceOrderReq{
				UserID: "userID",
				Lines:  []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(nil, errors.New("error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "Missing UserID",
			req: &domain.PlaceOrderReq{
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup:   func() {},
			wantErr: true,
		},
		{
			name: "CreateOrder fail",
			req: &domain.PlaceOrderReq{
				UserID: "userID",
				Lines:  []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(&model.Product{Name: "product", Price: 1.1}, nil).Times(1)
				suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, "", float64(0)).
					Return(nil, errors.New("error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "With coupon",
			req: &domain.PlaceOrderReq{
				UserID: "userID", CouponCode: "SAVE10",
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockCouponSvc.On("ApplyForUser", mock.Anything, "SAVE10", "userID", float64(20)).
					Return(float64(2), &model.Coupon{ID: "c1", Code: "SAVE10"}, nil).Times(1)
				suite.mockCouponSvc.On("IncrUsedCount", mock.Anything, "c1").Return(nil).Times(1)
				happyPath("SAVE10", float64(2))
			},
		},
		{
			name: "Invalid coupon",
			req: &domain.PlaceOrderReq{
				UserID: "userID", CouponCode: "INVALID",
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(&model.Product{Name: "product", Price: 10.0}, nil).Times(1)
				suite.mockCouponSvc.On("ApplyForUser", mock.Anything, "INVALID", "userID", float64(20)).
					Return(float64(0), (*model.Coupon)(nil), errors.New("coupon not found")).Times(1)
			},
			wantErr: true,
		},
		{
			name:    "ReserveStock fail rolls back",
			wantErr: true,
			req: &domain.PlaceOrderReq{
				UserID: "userID",
				Lines:  []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(&model.Product{Name: "product", Price: 1.1}, nil).Times(1)
				suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, "", float64(0)).
					Return(&model.Order{ID: "orderID", UserID: "userID", Lines: []*model.OrderLine{{ProductID: "productID", Quantity: 2}}}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Times(1)
				suite.mockProductRepo.On("ReserveStock", mock.Anything, "productID", 2).Return(errors.New("insufficient")).Times(1)
			},
		},
		{
			name: "Coupon IncrUsedCount fail rolls back order",
			req: &domain.PlaceOrderReq{
				UserID: "userID", CouponCode: "SAVE10",
				Lines: []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(&model.Product{Name: "product", Price: 10.0}, nil).Times(1)
				suite.mockCouponSvc.On("ApplyForUser", mock.Anything, "SAVE10", "userID", float64(20)).
					Return(float64(2), &model.Coupon{ID: "c1", Code: "SAVE10"}, nil).Times(1)
				suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, "SAVE10", float64(2)).
					Return(&model.Order{ID: "orderID", UserID: "userID", Lines: []*model.OrderLine{{ProductID: "productID", Quantity: 2}}}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Times(1)
				suite.mockProductRepo.On("ReserveStock", mock.Anything, "productID", 2).Return(nil).Times(1)
				suite.mockReservationRepo.On("CreateMany", mock.Anything, mock.Anything).Return(nil).Times(1)
				suite.mockCouponSvc.On("IncrUsedCount", mock.Anything, "c1").Return(errors.New("incr error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "GetUser for notification fail",
			req: &domain.PlaceOrderReq{
				UserID: "userID",
				Lines:  []domain.PlaceOrderLineReq{{ProductID: "productID", Quantity: 2}},
			},
			setup: func() {
				suite.mockProductRepo.On("GetProductByID", mock.Anything, "productID").
					Return(&model.Product{Name: "product", Price: 1.1}, nil).Times(1)
				suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, "", float64(0)).
					Return(&model.Order{ID: "orderID", UserID: "userID", Lines: []*model.OrderLine{{ProductID: "productID", Quantity: 2}}}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Times(1)
				suite.mockProductRepo.On("ReserveStock", mock.Anything, "productID", 2).Return(nil).Times(1)
				suite.mockReservationRepo.On("CreateMany", mock.Anything, mock.Anything).Return(nil).Times(1)
				suite.mockUserRepo.On("GetUserByID", mock.Anything, "userID").
					Return(nil, errors.New("user not found")).Times(1)
			},
			sleep: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			order, err := suite.service.PlaceOrder(context.Background(), tc.req)
			if tc.wantErr {
				suite.Nil(order)
				suite.NotNil(err)
				if tc.expectedError != nil {
					suite.ErrorIs(err, tc.expectedError)
				}
			} else {
				suite.Require().NoError(err)
				suite.Require().NotNil(order)
				result := domain.OrderFromModel(order)
				suite.Equal(tc.req.ShippingAddress, result.ShippingAddress)
				suite.Equal(tc.req.Note, result.Note)
			}
			if tc.sleep {
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestCancelOrder() {
	tests := []struct {
		name    string
		setup   func()
		wantErr bool
	}{
		{
			name: "Success pending_payment",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusPendingPayment}, nil).Times(1)
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, mock.Anything).
					Return([]*model.StockReservation{}, nil).Times(1)
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, mock.Anything, model.ReservationStatusReleased).
					Return(nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusCancelled,
				}).Return(nil).Times(1)
			},
		},
		{
			name: "Success payment_failed releases active reservations",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusPaymentFailed}, nil).Times(1)
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, "orderID").
					Return([]*model.StockReservation{{ID: "r1", ProductID: "p1", Quantity: 2}}, nil).Times(1)
				suite.mockProductRepo.On("ReleaseReservation", mock.Anything, "p1", 2).Return(nil).Times(1)
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).
					Return(nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusCancelled,
				}).Return(nil).Times(1)
			},
		},
		{
			name: "Rejects in-progress status",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusInProgress}, nil).Times(1)
			},
			wantErr: true,
		},
		{
			name: "Update fail",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusPendingPayment}, nil).Times(1)
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, mock.Anything).
					Return([]*model.StockReservation{}, nil).Times(1)
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, mock.Anything, model.ReservationStatusReleased).
					Return(nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusCancelled,
				}).Return(errors.New("error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "Different user",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{UserID: "userID1", TotalPrice: 111.1, Status: model.OrderStatusPendingPayment}, nil).Times(1)
			},
			wantErr: true,
		},
		{
			name: "Invalid status",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{UserID: "userID", TotalPrice: 111.1, Status: model.OrderStatusCancelled}, nil).Times(1)
			},
			wantErr: true,
		},
		{
			name: "GetOrderByID fail",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(nil, errors.New("error")).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			order, err := suite.service.CancelOrder(context.Background(), "orderID", "userID")
			if tc.wantErr {
				suite.Nil(order)
				suite.NotNil(err)
			} else {
				suite.NotNil(order)
				suite.Equal(model.OrderStatusCancelled, order.Status)
				suite.Nil(err)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestUpdateOrderStatus() {
	tests := []struct {
		name    string
		setup   func()
		wantErr bool
		sleep   bool
	}{
		{
			name: "Success",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusInProgress}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusDone,
				}).Return(nil).Times(1)
				suite.mockUserRepo.On("GetUserByID", mock.Anything, "userID").
					Return(&model.User{ID: "userID", Email: "user@test.com"}, nil).Maybe()
				suite.mockNotifier.On("SendOrderStatusChanged", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return(nil).Maybe()
			},
		},
		{
			name: "GetOrder fail",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(nil, errors.New("not found")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "Update fail",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusInProgress}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusDone,
				}).Return(errors.New("db error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "GetUser fail (goroutine)",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusInProgress}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusDone,
				}).Return(nil).Times(1)
				suite.mockUserRepo.On("GetUserByID", mock.Anything, "userID").
					Return(nil, errors.New("user not found")).Times(1)
			},
			sleep: true,
		},
		{
			name: "Send notification fail (goroutine)",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusInProgress}, nil).Times(1)
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusDone,
				}).Return(nil).Times(1)
				suite.mockUserRepo.On("GetUserByID", mock.Anything, "userID").
					Return(&model.User{ID: "userID", Email: "user@test.com"}, nil).Times(1)
				suite.mockNotifier.On("SendOrderStatusChanged", mock.Anything, mock.Anything, "user@test.com", string(model.OrderStatusDone)).
					Return(errors.New("notif error")).Times(1)
			},
			sleep: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			order, err := suite.service.UpdateOrderStatus(context.Background(), "orderID", model.OrderStatusDone)
			if tc.wantErr {
				suite.Nil(order)
				suite.NotNil(err)
			} else {
				suite.NotNil(order)
				suite.Equal(model.OrderStatusDone, order.Status)
				suite.Nil(err)
			}
			if tc.sleep {
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestGetOrderForActor() {
	suite.Run("Owner allowed", func() {
		suite.SetupTest()
		suite.mockRepo.On("GetOrderByID", mock.Anything, "o1", true).
			Return(&model.Order{ID: "o1", UserID: "u1"}, nil).Once()
		o, err := suite.service.GetOrderForActor(context.Background(), "o1", "u1", "customer")
		suite.NoError(err)
		suite.Equal("o1", o.ID)
	})
	suite.Run("Admin allowed for other user order", func() {
		suite.SetupTest()
		suite.mockRepo.On("GetOrderByID", mock.Anything, "o1", true).
			Return(&model.Order{ID: "o1", UserID: "u1"}, nil).Once()
		o, err := suite.service.GetOrderForActor(context.Background(), "o1", "admin-1", "admin")
		suite.NoError(err)
		suite.Equal("o1", o.ID)
	})
	suite.Run("Non-owner customer forbidden", func() {
		suite.SetupTest()
		suite.mockRepo.On("GetOrderByID", mock.Anything, "o1", true).
			Return(&model.Order{ID: "o1", UserID: "u1"}, nil).Once()
		_, err := suite.service.GetOrderForActor(context.Background(), "o1", "u2", "customer")
		suite.ErrorIs(err, apperror.ErrForbidden)
	})
}

func (suite *OrderServiceTestSuite) TestGetAllOrders() {
	suite.SetupTest()
	suite.mockRepo.On("GetAllOrders", mock.Anything, mock.Anything).
		Return([]*model.Order{{ID: "o1"}}, &paging.Pagination{Total: 1}, nil).Once()
	orders, pg, err := suite.service.GetAllOrders(context.Background(), &domain.ListOrderReq{})
	suite.NoError(err)
	suite.Len(orders, 1)
	suite.Equal(int64(1), pg.Total)
}

func (suite *OrderServiceTestSuite) TestCancelUnpaidOrderSystem() {
	tests := []struct {
		name      string
		setup     func()
		wantErr   bool
		wantErrIs error
	}{
		{
			name: "Success pending_payment releases active reservations",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusPendingPayment}, nil).Once()
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, "orderID").
					Return([]*model.StockReservation{{ID: "r1", ProductID: "p1", Quantity: 3}}, nil).Once()
				suite.mockProductRepo.On("ReleaseReservation", mock.Anything, "p1", 3).Return(nil).Once()
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).
					Return(nil).Once()
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusCancelled,
				}).Return(nil).Once()
			},
		},
		{
			name: "Success new releases active reservations",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusNew}, nil).Once()
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, "orderID").
					Return([]*model.StockReservation{{ID: "r1", ProductID: "p1", Quantity: 2}}, nil).Once()
				suite.mockProductRepo.On("ReleaseReservation", mock.Anything, "p1", 2).Return(nil).Once()
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).
					Return(nil).Once()
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusCancelled,
				}).Return(nil).Once()
			},
		},
		{
			name: "Success payment_failed releases active reservations",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusPaymentFailed}, nil).Once()
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, "orderID").
					Return([]*model.StockReservation{{ID: "r1", ProductID: "p1", Quantity: 1}}, nil).Once()
				suite.mockProductRepo.On("ReleaseReservation", mock.Anything, "p1", 1).Return(nil).Once()
				suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{"r1"}, model.ReservationStatusReleased).
					Return(nil).Once()
				suite.mockRepo.On("UpdateOrder", mock.Anything, &model.Order{
					ID: "orderID", UserID: "userID", Status: model.OrderStatusCancelled,
				}).Return(nil).Once()
			},
		},
		{
			name: "Not found",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(nil, gorm.ErrRecordNotFound).Once()
			},
			wantErr:   true,
			wantErrIs: gorm.ErrRecordNotFound,
		},
		{
			name: "Idempotent when already cancelled",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusCancelled}, nil).Once()
			},
		},
		{
			name: "Rejects paid order",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusPaid}, nil).Once()
			},
			wantErr:   true,
			wantErrIs: apperror.ErrInvalidStatus,
		},
		{
			name: "Rejects in-progress order",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusInProgress}, nil).Once()
			},
			wantErr:   true,
			wantErrIs: apperror.ErrInvalidStatus,
		},
		{
			name: "Rejects done order",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusDone}, nil).Once()
			},
			wantErr:   true,
			wantErrIs: apperror.ErrInvalidStatus,
		},
		{
			name: "ReleaseReservation error propagates",
			setup: func() {
				suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "orderID").
					Return(&model.Order{ID: "orderID", UserID: "userID", Status: model.OrderStatusPendingPayment}, nil).Once()
				suite.mockReservationRepo.On("FindActiveByOrderID", mock.Anything, "orderID").
					Return([]*model.StockReservation{{ID: "r1", ProductID: "p1", Quantity: 2}}, nil).Once()
				suite.mockProductRepo.On("ReleaseReservation", mock.Anything, "p1", 2).
					Return(errors.New("release failed")).Once()
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			order, err := suite.service.CancelUnpaidOrderSystem(context.Background(), "orderID")
			if tc.wantErr {
				suite.Nil(order)
				suite.Error(err)
				if tc.wantErrIs != nil {
					suite.ErrorIs(err, tc.wantErrIs)
				}
			} else {
				suite.NoError(err)
				suite.NotNil(order)
				suite.Equal(model.OrderStatusCancelled, order.Status)
			}
		})
	}
}

func (suite *OrderServiceTestSuite) TestPlaceOrderInTx() {
	suite.Run("Nil txDB rejected", func() {
		suite.SetupTest()
		_, err := suite.service.PlaceOrderInTx(context.Background(), nil, &domain.PlaceOrderReq{
			UserID: "userID",
			Lines:  []domain.PlaceOrderLineReq{{ProductID: "p1", Quantity: 1}},
		})
		suite.Error(err)
	})

	suite.Run("Success with coupon inside caller txDB", func() {
		suite.SetupTest()
		suite.mockProductRepo.On("GetProductByID", mock.Anything, "p1").
			Return(&model.Product{ID: "p1", Name: "product", Price: 10}, nil).Once()
		suite.mockCouponSvc.On("ApplyForUser", mock.Anything, "CMP-123", "userID", float64(20)).
			Return(float64(5), &model.Coupon{ID: "c1", Code: "CMP-123"}, nil).Once()
		suite.mockRepo.On("CreateOrder", mock.Anything, "userID", mock.Anything, "CMP-123", float64(5)).
			Return(&model.Order{ID: "o1", UserID: "userID", Lines: []*model.OrderLine{{ProductID: "p1", Quantity: 2}}}, nil).Once()
		suite.mockRepo.On("UpdateOrder", mock.Anything, mock.Anything).Return(nil).Once()
		suite.mockProductRepo.On("ReserveStock", mock.Anything, "p1", 2).Return(nil).Once()
		suite.mockReservationRepo.On("CreateMany", mock.Anything, mock.Anything).Return(nil).Once()
		suite.mockCouponSvc.On("IncrUsedCount", mock.Anything, "c1").Return(nil).Once()

		order, err := suite.service.PlaceOrderInTx(context.Background(), suite.mockDB, &domain.PlaceOrderReq{
			UserID:     "userID",
			CouponCode: "CMP-123",
			Lines:      []domain.PlaceOrderLineReq{{ProductID: "p1", Quantity: 2}},
		})
		suite.NoError(err)
		suite.Require().NotNil(order)
		suite.Equal("o1", order.ID)
		suite.Equal(model.OrderStatusPendingPayment, order.Status)
		suite.Require().Len(order.Lines, 1)
		suite.NotNil(order.Lines[0].Product)
	})

	suite.Run("Targeted coupon ownership error propagates", func() {
		suite.SetupTest()
		suite.mockProductRepo.On("GetProductByID", mock.Anything, "p1").
			Return(&model.Product{ID: "p1", Name: "product", Price: 10}, nil).Once()
		suite.mockCouponSvc.On("ApplyForUser", mock.Anything, "CMP-OTHER", "userID", float64(20)).
			Return(float64(0), (*model.Coupon)(nil), apperror.ErrForbidden).Once()

		_, err := suite.service.PlaceOrderInTx(context.Background(), suite.mockDB, &domain.PlaceOrderReq{
			UserID:     "userID",
			CouponCode: "CMP-OTHER",
			Lines:      []domain.PlaceOrderLineReq{{ProductID: "p1", Quantity: 2}},
		})
		suite.ErrorIs(err, apperror.ErrForbidden)
	})
}

func (suite *OrderServiceTestSuite) TestExecutePaidCancelInTx() {
	now := time.Now().UTC().Truncate(time.Second)

	suite.Run("Nil txDB rejected", func() {
		suite.SetupTest()
		_, err := suite.service.ExecutePaidCancelInTx(context.Background(), nil, "o1", &now)
		suite.Error(err)
	})

	suite.Run("Success restores stock in product_id ASC order and marks cancelled", func() {
		suite.SetupTest()
		suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
			Return(&model.Order{ID: "o1", UserID: "u1", Status: model.OrderStatusPaid, UpdatedAt: now}, nil).Once()
		suite.mockReservationRepo.On("FindCommittedByOrderID", mock.Anything, "o1").
			Return([]*model.StockReservation{
				{ID: "r2", ProductID: "p2", Quantity: 3, Status: model.ReservationStatusCommitted},
				{ID: "r1", ProductID: "p1", Quantity: 1, Status: model.ReservationStatusCommitted},
			}, nil).Once()

		var restoreOrder []string
		suite.mockProductRepo.On("RestoreStock", mock.Anything, "p1", 1).
			Run(func(args mock.Arguments) { restoreOrder = append(restoreOrder, args.String(1)) }).
			Return(nil).Once()
		suite.mockProductRepo.On("RestoreStock", mock.Anything, "p2", 3).
			Run(func(args mock.Arguments) { restoreOrder = append(restoreOrder, args.String(1)) }).
			Return(nil).Once()
		suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{"r1", "r2"}, model.ReservationStatusReleased).
			Return(nil).Once()
		suite.mockRepo.On("UpdateOrder", mock.Anything, mock.MatchedBy(func(o *model.Order) bool {
			return o.ID == "o1" && o.Status == model.OrderStatusCancelled
		})).Return(nil).Once()

		order, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &now)
		suite.NoError(err)
		suite.Require().NotNil(order)
		suite.Equal(model.OrderStatusCancelled, order.Status)
		suite.Equal([]string{"p1", "p2"}, restoreOrder)
	})

	suite.Run("Rejects non-paid status", func() {
		for _, st := range []model.OrderStatus{
			model.OrderStatusPendingPayment,
			model.OrderStatusCancelled,
			model.OrderStatusInProgress,
			model.OrderStatusDone,
		} {
			suite.SetupTest()
			suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
				Return(&model.Order{ID: "o1", Status: st, UpdatedAt: now}, nil).Once()

			_, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &now)
			suite.ErrorIs(err, apperror.ErrInvalidStatus)
		}
	})

	suite.Run("Rejects drifted UpdatedAt", func() {
		suite.SetupTest()
		drifted := now.Add(5 * time.Second)
		suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
			Return(&model.Order{ID: "o1", Status: model.OrderStatusPaid, UpdatedAt: drifted}, nil).Once()

		_, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &now)
		suite.ErrorIs(err, ErrOrderStateDrifted)
	})

	suite.Run("Allows sub-microsecond difference matching PG timestamptz precision", func() {
		suite.SetupTest()
		base := time.Date(2026, 11, 27, 10, 0, 0, 123456000, time.UTC)
		expectedWithSubMicro := base.Add(700 * time.Nanosecond)
		suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
			Return(&model.Order{ID: "o1", UserID: "u1", Status: model.OrderStatusPaid, UpdatedAt: base}, nil).Once()
		suite.mockReservationRepo.On("FindCommittedByOrderID", mock.Anything, "o1").
			Return([]*model.StockReservation{}, nil).Once()
		suite.mockReservationRepo.On("UpdateStatus", mock.Anything, []string{}, model.ReservationStatusReleased).
			Return(nil).Once()
		suite.mockRepo.On("UpdateOrder", mock.Anything, mock.MatchedBy(func(o *model.Order) bool {
			return o.ID == "o1" && o.Status == model.OrderStatusCancelled
		})).Return(nil).Once()

		order, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &expectedWithSubMicro)
		suite.NoError(err)
		suite.Equal(model.OrderStatusCancelled, order.Status)
	})

	suite.Run("Rejects microsecond-level drift", func() {
		suite.SetupTest()
		base := time.Date(2026, 11, 27, 10, 0, 0, 123456000, time.UTC)
		drifted := base.Add(time.Microsecond)
		suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
			Return(&model.Order{ID: "o1", Status: model.OrderStatusPaid, UpdatedAt: base}, nil).Once()

		_, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &drifted)
		suite.ErrorIs(err, ErrOrderStateDrifted)
	})

	suite.Run("RestoreStock failure aborts cancel", func() {
		suite.SetupTest()
		suite.mockRepo.On("GetOrderByIDForUpdate", mock.Anything, "o1").
			Return(&model.Order{ID: "o1", Status: model.OrderStatusPaid, UpdatedAt: now}, nil).Once()
		suite.mockReservationRepo.On("FindCommittedByOrderID", mock.Anything, "o1").
			Return([]*model.StockReservation{
				{ID: "r1", ProductID: "p1", Quantity: 2, Status: model.ReservationStatusCommitted},
			}, nil).Once()
		suite.mockProductRepo.On("RestoreStock", mock.Anything, "p1", 2).
			Return(errors.New("product missing")).Once()

		_, err := suite.service.ExecutePaidCancelInTx(context.Background(), suite.mockDB, "o1", &now)
		suite.Error(err)
	})
}
