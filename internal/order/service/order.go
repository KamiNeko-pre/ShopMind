package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"gorm.io/gorm"

	"goshop/internal/order/domain"
	"goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
	"goshop/pkg/eventbus"
	"goshop/pkg/notification"
	"goshop/pkg/paging"
	"goshop/pkg/payment"
)

// ReservationTTL is how long a placed order holds reserved stock before the sweeper releases
// it and cancels the order. Tuned for an interactive checkout — long enough to clear payment,
// short enough that abandoned carts don't starve other shoppers.
const ReservationTTL = 15 * time.Minute

// LowStockThreshold is the available-stock floor at or below which a LowStock event is
// published after a commit. Matches the FE badge threshold so admin alerts and customer
// "Low stock" badges fire on the same boundary.
const LowStockThreshold = 5

//go:generate mockery --name=OrderService
type OrderService interface {
	PlaceOrder(ctx context.Context, req *domain.PlaceOrderReq) (*model.Order, error)
	// PlaceOrderInTx creates and reserves an order inside a caller-managed transaction.
	PlaceOrderInTx(ctx context.Context, txDB dbs.Database, req *domain.PlaceOrderReq) (*model.Order, error)
	GetOrderByID(ctx context.Context, id string) (*model.Order, error)
	GetOrderForActor(ctx context.Context, orderID, actorID, actorRole string) (*model.Order, error)
	GetMyOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error)
	GetAllOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error)
	CancelOrder(ctx context.Context, orderID, userID string) (*model.Order, error)
	// CancelUnpaidOrderSystem cancels an unpaid order on behalf of a system trigger (e.g.
	// payment webhook) without ownership checks, releasing active stock reservations
	// atomically. Idempotent for already-cancelled orders; rejects paid/fulfilled orders.
	CancelUnpaidOrderSystem(ctx context.Context, orderID string) (*model.Order, error)
	// ExecutePaidCancelInTx cancels a paid order inside a caller-managed transaction,
	// checking for status == paid and optional updated_at drift, restoring committed stock
	// in product_id ASC order, marking reservations released, and flipping order status to cancelled.
	ExecutePaidCancelInTx(ctx context.Context, txDB dbs.Database, orderID string, expectedUpdatedAt *time.Time) (*model.Order, error)
	UpdateOrderStatus(ctx context.Context, orderID string, status model.OrderStatus) (*model.Order, error)
	// MarkOrderPaid commits the order's stock reservations and flips its status to paid. Idempotent
	// per order: a second call on an already-paid order is a no-op.
	MarkOrderPaid(ctx context.Context, orderID string) (*model.Order, error)
	// SweepExpiredReservations releases reservations past their TTL whose parent order is still
	// pending payment, and cancels those orders. Returns the number of reservations released.
	SweepExpiredReservations(ctx context.Context, batchSize int) (int, error)
}

// TransactionalOrderService also applies a payment update while holding the order lock.
type TransactionalOrderService interface {
	OrderService
	LockOrderForPayment(ctx context.Context, txDB dbs.Database, orderID string) (*model.Order, error)
	ApplyPaymentStatusInTx(ctx context.Context, txDB dbs.Database, orderID string, updatePayment func(model.OrderStatus) (model.OrderStatus, error)) (afterCommit func(), err error)
}

type orderService struct {
	validator       validation.Validation
	db              dbs.Database
	repo            orderRepo.OrderRepository
	productRepo     orderRepo.ProductRepository
	userRepo        orderRepo.UserRepository
	reservationRepo orderRepo.ReservationRepository
	couponSvc       CouponService
	notifier        notification.Notifier
	bus             eventbus.Bus
}

// SetEventBus wires an optional event bus. When set, the service publishes domain
// events (currently LowStock after commit) without coupling notification transports
// into the order service itself. Safe to leave unset for tests.
func (s *orderService) SetEventBus(bus eventbus.Bus) { s.bus = bus }

func NewOrderService(
	validator validation.Validation,
	db dbs.Database,
	repo orderRepo.OrderRepository,
	productRepo orderRepo.ProductRepository,
	userRepo orderRepo.UserRepository,
	reservationRepo orderRepo.ReservationRepository,
	couponSvc CouponService,
	notifier notification.Notifier,
) TransactionalOrderService {
	return &orderService{
		validator:       validator,
		db:              db,
		repo:            repo,
		productRepo:     productRepo,
		userRepo:        userRepo,
		reservationRepo: reservationRepo,
		couponSvc:       couponSvc,
		notifier:        notifier,
	}
}

func (s *orderService) PlaceOrder(ctx context.Context, req *domain.PlaceOrderReq) (*model.Order, error) {
	if err := s.validator.ValidateStruct(req); err != nil {
		return nil, err
	}
	if len(req.IdempotencyKey) > 255 {
		return nil, apperror.ErrBadRequest
	}

	// Fingerprint validated checkout fields independently of cart line order.
	var requestHash string
	if req.IdempotencyKey != "" {
		canonical := *req
		canonical.Lines = slices.Clone(req.Lines)
		sort.Slice(canonical.Lines, func(i, j int) bool {
			a, b := canonical.Lines[i], canonical.Lines[j]
			if a.ProductID == b.ProductID {
				return a.Quantity < b.Quantity
			}
			return a.ProductID < b.ProductID
		})
		body, err := json.Marshal(canonical)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(body)
		requestHash = hex.EncodeToString(digest[:])
	}

	var order *model.Order
	var created bool
	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		if req.IdempotencyKey != "" {
			checkout, err := orderRepo.ClaimCheckout(ctx, txDB, req.UserID, req.IdempotencyKey, requestHash)
			if err != nil {
				return err
			}
			if checkout != nil {
				if checkout.RequestHash != requestHash {
					return ErrOrderIdempotencyConflict
				}
				order, err = orderRepo.NewOrderRepository(txDB).GetOrderByID(ctx, checkout.OrderID, true)
				return err
			}
		}
		var err error
		order, err = s.PlaceOrderInTx(ctx, txDB, req)
		if err != nil {
			return err
		}
		created = true
		if req.IdempotencyKey != "" {
			return orderRepo.CompleteCheckout(ctx, txDB, req.UserID, req.IdempotencyKey, order.ID)
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	if !created {
		return order, nil
	}

	go func(orderID, userID string) {
		notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		user, err := s.userRepo.GetUserByID(notifyCtx, userID)
		if err != nil {
			logger.Error("Failed to get user for notification: ", err)
			return
		}
		if err := s.notifier.SendOrderPlaced(notifyCtx, orderID, user.Email); err != nil {
			logger.Error("Failed to send order placed notification: ", err)
		}
	}(order.ID, req.UserID)

	return order, nil
}

func (s *orderService) PlaceOrderInTx(ctx context.Context, txDB dbs.Database, req *domain.PlaceOrderReq) (*model.Order, error) {
	if txDB == nil {
		return nil, errors.New("place order in tx: txDB is nil")
	}
	if err := s.validator.ValidateStruct(req); err != nil {
		return nil, err
	}

	txOrderRepo, txProductRepo, txReservationRepo, txCouponRepo := s.txRepos(txDB)

	lines := make([]*model.OrderLine, len(req.Lines))
	for i, l := range req.Lines {
		lines[i] = &model.OrderLine{ProductID: l.ProductID, Quantity: l.Quantity}
	}

	productMap := make(map[string]*model.Product)
	for _, line := range lines {
		product, err := txProductRepo.GetProductByID(ctx, line.ProductID)
		if err != nil {
			return nil, err
		}
		line.Price = product.Price * float64(line.Quantity)
		productMap[line.ProductID] = product
	}

	var totalPrice float64
	for _, line := range lines {
		totalPrice += line.Price
	}

	var discountAmount float64
	var couponCode string
	var couponID string
	if req.CouponCode != "" {
		discount, coupon, err := s.couponSvc.ApplyForUser(ctx, req.CouponCode, req.UserID, totalPrice)
		if err != nil {
			return nil, err
		}
		discountAmount = discount
		couponCode = coupon.Code
		couponID = coupon.ID
	}

	finalCents := payment.USDMinorUnits(totalPrice - discountAmount)
	quoteChanged := req.ExpectedFinalPrice != nil && finalCents != payment.USDMinorUnits(*req.ExpectedFinalPrice)
	overBudget := req.MaxFinalPrice != nil && finalCents > payment.USDMinorUnits(*req.MaxFinalPrice)
	if quoteChanged || overBudget {
		return nil, ErrQuoteChanged
	}
	if finalCents < payment.MinimumUSDChargeCents {
		return nil, payment.ErrAmountTooLow
	}

	// Reserve stock + create order + persist reservations + bump coupon usage atomically.
	// Reservations hold inventory until payment clears or the sweeper releases them.
	// Sort lines by ProductID ASC when reserving stock to prevent AB-BA deadlocks.
	sortedLines := append([]*model.OrderLine(nil), lines...)
	sort.Slice(sortedLines, func(i, j int) bool {
		return sortedLines[i].ProductID < sortedLines[j].ProductID
	})

	o, err := txOrderRepo.CreateOrder(ctx, req.UserID, lines, couponCode, discountAmount)
	if err != nil {
		return nil, err
	}
	o.Status = model.OrderStatusPendingPayment
	o.ShippingAddress = req.ShippingAddress
	o.Note = req.Note
	if err := txOrderRepo.UpdateOrder(ctx, o); err != nil {
		return nil, err
	}

	expiresAt := time.Now().Add(ReservationTTL)
	reservations := make([]*model.StockReservation, 0, len(sortedLines))
	for _, line := range sortedLines {
		qty := int(line.Quantity) //nolint:gosec // bounded by validation (lte=5 lines, uint qty)
		if err := txProductRepo.ReserveStock(ctx, line.ProductID, qty); err != nil {
			if errors.Is(err, orderRepo.ErrInsufficientStock) {
				return nil, &InsufficientStockError{ProductID: line.ProductID, Requested: qty}
			}
			return nil, fmt.Errorf("reserve stock for product %s: %w", line.ProductID, err)
		}
		reservations = append(reservations, &model.StockReservation{
			OrderID:   o.ID,
			ProductID: line.ProductID,
			Quantity:  qty,
			Status:    model.ReservationStatusActive,
			ExpiresAt: expiresAt,
		})
	}
	if err := txReservationRepo.CreateMany(ctx, reservations); err != nil {
		return nil, fmt.Errorf("persist reservations: %w", err)
	}

	if couponID != "" {
		if txCouponRepo != nil {
			if err := txCouponRepo.IncrUsedCountForUser(ctx, couponID, req.UserID); err != nil {
				return nil, fmt.Errorf("increment coupon usage: %w", err)
			}
		} else if err := s.couponSvc.IncrUsedCount(ctx, couponID); err != nil {
			return nil, fmt.Errorf("increment coupon usage: %w", err)
		}
	}

	for _, line := range o.Lines {
		line.Product = productMap[line.ProductID]
	}

	return o, nil
}

func (s *orderService) GetOrderByID(ctx context.Context, id string) (*model.Order, error) {
	order, err := s.repo.GetOrderByID(ctx, id, true)
	if err != nil {
		return nil, err
	}

	return order, nil
}

func (s *orderService) LockOrderForPayment(ctx context.Context, txDB dbs.Database, orderID string) (*model.Order, error) {
	return orderRepo.LockOrder(ctx, txDB, orderID)
}

func (s *orderService) GetOrderForActor(ctx context.Context, orderID, actorID, actorRole string) (*model.Order, error) {
	order, err := s.repo.GetOrderByID(ctx, orderID, true)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperror.Wrap(apperror.ErrNotFound, err)
		}
		return nil, err
	}
	if actorRole != "admin" && order.UserID != actorID {
		return nil, apperror.ErrForbidden
	}
	return order, nil
}

func (s *orderService) GetMyOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error) {
	orders, pagination, err := s.repo.GetMyOrders(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	return orders, pagination, err
}

func (s *orderService) GetAllOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error) {
	return s.repo.GetAllOrders(ctx, req)
}

func (s *orderService) UpdateOrderStatus(ctx context.Context, orderID string, status model.OrderStatus) (*model.Order, error) {
	if status == model.OrderStatusCancelled {
		return s.CancelUnpaidOrderSystem(ctx, orderID)
	}
	if status != model.OrderStatusInProgress && status != model.OrderStatusDone {
		return nil, apperror.ErrInvalidStatus
	}

	var order *model.Order
	changed := false
	if err := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		txOrderRepo, _, _, _ := s.txRepos(txDB)
		var err error
		order, err = txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
		if err != nil {
			return err
		}
		if order.Status == status {
			return nil
		}
		if (order.Status != model.OrderStatusPaid || status != model.OrderStatusInProgress) &&
			(order.Status != model.OrderStatusInProgress || status != model.OrderStatusDone) {
			return apperror.ErrInvalidStatus
		}
		order.Status = status
		changed = true
		return txOrderRepo.UpdateOrder(ctx, order)
	}); err != nil {
		return nil, err
	}
	if changed {
		s.notifyOrderStatusChanged(order.ID, order.UserID, status)
	}
	return order, nil
}

func (s *orderService) notifyOrderStatusChanged(orderID, userID string, status model.OrderStatus) {
	go func(oID, uID, st string) {
		notifyCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		user, err := s.userRepo.GetUserByID(notifyCtx, uID)
		if err != nil {
			logger.Error("Failed to get user for notification: ", err)
			return
		}
		if user == nil {
			return
		}
		if err := s.notifier.SendOrderStatusChanged(notifyCtx, oID, user.Email, st); err != nil {
			logger.Error("Failed to send order status changed notification: ", err)
		}
	}(orderID, userID, string(status))
}

func (s *orderService) MarkOrderPaid(ctx context.Context, orderID string) (*model.Order, error) {
	var order *model.Order
	var committedProductIDs []string
	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		txOrderRepo, txProductRepo, txReservationRepo, _ := s.txRepos(txDB)

		lockedOrder, err := txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
		if err != nil {
			return err
		}
		committedProductIDs, err = commitLockedOrder(ctx, txOrderRepo, txProductRepo, txReservationRepo, lockedOrder)
		if err != nil {
			return err
		}
		order = lockedOrder
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	s.publishLowStock(ctx, committedProductIDs)
	return order, nil
}

func commitLockedOrder(ctx context.Context, orders orderRepo.OrderRepository, products orderRepo.ProductRepository, reservations orderRepo.ReservationRepository, order *model.Order) ([]string, error) {
	switch order.Status {
	case model.OrderStatusPaid:
		return nil, nil
	case model.OrderStatusPendingPayment, model.OrderStatusPaymentFailed, model.OrderStatusNew:
	default:
		return nil, apperror.ErrInvalidStatus
	}
	active, err := reservations.FindActiveByOrderID(ctx, order.ID)
	if err != nil {
		return nil, err
	}
	if len(active) == 0 {
		return nil, apperror.ErrInvalidStatus
	}
	sortReservationsByProductID(active)
	productIDs := make([]string, 0, len(active))
	for _, res := range active {
		if err := products.CommitReservation(ctx, res.ProductID, res.Quantity); err != nil {
			return nil, fmt.Errorf("commit reservation %s: %w", res.ID, err)
		}
		productIDs = append(productIDs, res.ProductID)
	}
	if err := reservations.UpdateStatus(ctx, reservationIDs(active), model.ReservationStatusCommitted); err != nil {
		return nil, err
	}
	order.Status = model.OrderStatusPaid
	return productIDs, orders.UpdateOrder(ctx, order)
}

// ApplyPaymentStatusInTx locks the order before the payment row can change, matching
// the lock order used by refunds. The caller runs afterCommit only after a successful commit.
func (s *orderService) ApplyPaymentStatusInTx(ctx context.Context, txDB dbs.Database, orderID string, updatePayment func(model.OrderStatus) (model.OrderStatus, error)) (func(), error) {
	orders, products, reservations, _ := s.txRepos(txDB)
	order, err := orders.GetOrderByIDForUpdate(ctx, orderID)
	if err != nil {
		return nil, err
	}
	status, err := updatePayment(order.Status)
	if err != nil {
		return nil, err
	}
	switch status {
	case "":
		return nil, nil
	case model.OrderStatusPaid:
		productIDs, err := commitLockedOrder(ctx, orders, products, reservations, order)
		if err != nil {
			return nil, err
		}
		return func() { s.publishLowStock(ctx, productIDs) }, nil
	case model.OrderStatusCancelled:
		return nil, cancelLockedUnpaidOrder(ctx, orders, products, reservations, order)
	case model.OrderStatusPaymentFailed:
		if order.Status == status {
			return nil, nil
		}
		if order.Status != model.OrderStatusPendingPayment {
			return nil, apperror.ErrInvalidStatus
		}
		order.Status = status
		if err := orders.UpdateOrder(ctx, order); err != nil {
			return nil, err
		}
		return func() { s.notifyOrderStatusChanged(order.ID, order.UserID, status) }, nil
	default:
		return nil, apperror.ErrInvalidStatus
	}
}

// publishLowStock fires a LowStock event for each product whose available stock is at
// or below the threshold. Best-effort: a fetch failure is logged but does not fail the
// commit, since payment has already cleared.
func (s *orderService) publishLowStock(ctx context.Context, productIDs []string) {
	if len(productIDs) == 0 {
		return
	}
	bus := s.bus
	if bus == nil {
		bus = eventbus.Default()
	}
	for _, pid := range productIDs {
		p, err := s.productRepo.GetProductByID(ctx, pid)
		if err != nil {
			logger.Error("low_stock check: get product failed", err)
			continue
		}
		available := p.StockQuantity - p.ReservedQuantity
		if available <= LowStockThreshold {
			bus.Publish(ctx, eventbus.LowStock{
				ProductID: pid,
				Available: available,
				Threshold: LowStockThreshold,
			})
		}
	}
}

func (s *orderService) CancelOrder(ctx context.Context, orderID, userID string) (*model.Order, error) {
	var order *model.Order
	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		txOrderRepo, txProductRepo, txReservationRepo, _ := s.txRepos(txDB)

		lockedOrder, err := txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
		if err != nil {
			return err
		}
		if userID != lockedOrder.UserID {
			return apperror.ErrForbidden
		}
		if lockedOrder.Status == model.OrderStatusDone ||
			lockedOrder.Status == model.OrderStatusCancelled ||
			lockedOrder.Status == model.OrderStatusPaid ||
			lockedOrder.Status == model.OrderStatusInProgress {
			return apperror.ErrInvalidStatus
		}

		if err := releaseActiveReservationsWithRepos(ctx, txProductRepo, txReservationRepo, lockedOrder.ID); err != nil {
			return err
		}
		lockedOrder.Status = model.OrderStatusCancelled
		if err := txOrderRepo.UpdateOrder(ctx, lockedOrder); err != nil {
			return err
		}
		order = lockedOrder
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return order, nil
}

func (s *orderService) CancelUnpaidOrderSystem(ctx context.Context, orderID string) (*model.Order, error) {
	var order *model.Order
	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		txOrderRepo, txProductRepo, txReservationRepo, _ := s.txRepos(txDB)

		lockedOrder, err := txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
		if err != nil {
			return fmt.Errorf("lock order %s: %w", orderID, err)
		}
		if err := cancelLockedUnpaidOrder(ctx, txOrderRepo, txProductRepo, txReservationRepo, lockedOrder); err != nil {
			return err
		}
		order = lockedOrder
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return order, nil
}

func cancelLockedUnpaidOrder(ctx context.Context, orders orderRepo.OrderRepository, products orderRepo.ProductRepository, reservations orderRepo.ReservationRepository, order *model.Order) error {
	switch order.Status {
	case model.OrderStatusCancelled:
		return nil
	case model.OrderStatusNew, model.OrderStatusPendingPayment, model.OrderStatusPaymentFailed:
	default:
		return apperror.ErrInvalidStatus
	}
	if err := releaseActiveReservationsWithRepos(ctx, products, reservations, order.ID); err != nil {
		return fmt.Errorf("release reservations for order %s: %w", order.ID, err)
	}
	order.Status = model.OrderStatusCancelled
	if err := orders.UpdateOrder(ctx, order); err != nil {
		return fmt.Errorf("update order %s: %w", order.ID, err)
	}
	return nil
}

func (s *orderService) ExecutePaidCancelInTx(ctx context.Context, txDB dbs.Database, orderID string, expectedUpdatedAt *time.Time) (*model.Order, error) {
	if txDB == nil {
		return nil, errors.New("execute paid cancel in tx: txDB is nil")
	}
	txOrderRepo, txProductRepo, txReservationRepo, _ := s.txRepos(txDB)

	lockedOrder, err := txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if lockedOrder.Status != model.OrderStatusPaid {
		return nil, apperror.ErrInvalidStatus
	}
	if expectedUpdatedAt != nil &&
		!lockedOrder.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(expectedUpdatedAt.UTC().Truncate(time.Microsecond)) {
		return nil, ErrOrderStateDrifted
	}

	reservations, err := txReservationRepo.FindCommittedByOrderID(ctx, lockedOrder.ID)
	if err != nil {
		return nil, err
	}
	sortReservationsByProductID(reservations)
	for _, res := range reservations {
		if err := txProductRepo.RestoreStock(ctx, res.ProductID, res.Quantity); err != nil {
			return nil, fmt.Errorf("restore stock for reservation %s: %w", res.ID, err)
		}
	}
	if err := txReservationRepo.UpdateStatus(ctx, reservationIDs(reservations), model.ReservationStatusReleased); err != nil {
		return nil, err
	}
	lockedOrder.Status = model.OrderStatusCancelled
	if err := txOrderRepo.UpdateOrder(ctx, lockedOrder); err != nil {
		return nil, err
	}
	return lockedOrder, nil
}

func (s *orderService) SweepExpiredReservations(ctx context.Context, batchSize int) (int, error) {
	if batchSize <= 0 {
		batchSize = 100
	}
	expired, err := s.reservationRepo.FindExpired(ctx, time.Now(), batchSize)
	if err != nil {
		return 0, err
	}
	if len(expired) == 0 {
		return 0, nil
	}

	// The batch selects orders to process. An order can have more reservations
	// than the rows returned in this batch.
	byOrder := make(map[string]struct{}, len(expired))
	for _, r := range expired {
		byOrder[r.OrderID] = struct{}{}
	}

	released := 0
	for orderID := range byOrder {
		orderMissing := false
		var cancelledOrder *model.Order
		releasedForOrder := 0
		txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
			txOrderRepo, txProductRepo, txReservationRepo, _ := s.txRepos(txDB)

			order, err := txOrderRepo.GetOrderByIDForUpdate(ctx, orderID)
			if err != nil {
				// Orphaned reservation: the order row was deleted (or soft-deleted) but the
				// reservation lived on. Still release the held stock and mark the rows so
				// they don't keep showing up in the sweep — there's just no order to cancel.
				if errors.Is(err, gorm.ErrRecordNotFound) {
					orderMissing = true
				} else {
					return err
				}
			} else if order.Status != model.OrderStatusPendingPayment &&
				order.Status != model.OrderStatusNew &&
				order.Status != model.OrderStatusPaymentFailed &&
				order.Status != model.OrderStatusCancelled {
				// Paid / fulfilled order's reservations should have been committed already,
				// not released. Skip without touching stock.
				return nil
			}
			active, err := txReservationRepo.FindActiveByOrderID(ctx, orderID)
			if err != nil || len(active) == 0 {
				return err
			}
			sortReservationsByProductID(active)
			for _, r := range active {
				if err := txProductRepo.ReleaseReservation(ctx, r.ProductID, r.Quantity); err != nil {
					// Drift recovery: if the counter is already drained (re-seed, prior
					// half-completed sweep, etc.) treat the release as done so we can still
					// mark the reservation row 'released' and stop the error loop.
					if !errors.Is(err, orderRepo.ErrReservationAlreadyReleased) {
						return fmt.Errorf("release reservation %s: %w", r.ID, err)
					}
					logger.Warnf("sweep order %s: product %s reserved_quantity already drained, skipping release", orderID, r.ProductID)
				}
			}
			ids := reservationIDs(active)
			if err := txReservationRepo.UpdateStatus(ctx, ids, model.ReservationStatusReleased); err != nil {
				return err
			}
			releasedForOrder = len(active)
			if orderMissing || order.Status == model.OrderStatusCancelled {
				return nil
			}
			order.Status = model.OrderStatusCancelled
			cancelledOrder = order
			return txOrderRepo.UpdateOrder(ctx, order)
		})
		if txErr != nil {
			logger.Errorf("sweep order %s: %s", orderID, txErr)
			continue
		}
		released += releasedForOrder
		if orderMissing && releasedForOrder > 0 {
			logger.Warnf("sweep order %s: order row missing, released %d orphaned reservation(s)", orderID, releasedForOrder)
		}
		if cancelledOrder != nil {
			s.notifyOrderStatusChanged(cancelledOrder.ID, cancelledOrder.UserID, model.OrderStatusCancelled)
		}
	}
	return released, nil
}

func (s *orderService) txRepos(txDB dbs.Database) (
	orderRepo.OrderRepository,
	orderRepo.ProductRepository,
	orderRepo.ReservationRepository,
	orderRepo.CouponRepository,
) {
	if txDB == s.db {
		// Mock-based unit tests pass s.db back into RunInTx; reuse injected mocks.
		return s.repo, s.productRepo, s.reservationRepo, nil
	}
	return orderRepo.NewOrderRepository(txDB),
		orderRepo.NewProductRepository(txDB),
		orderRepo.NewReservationRepository(txDB),
		orderRepo.NewCouponRepository(txDB)
}

func sortReservationsByProductID(rs []*model.StockReservation) {
	sort.Slice(rs, func(i, j int) bool {
		return rs[i].ProductID < rs[j].ProductID
	})
}

func releaseActiveReservationsWithRepos(
	ctx context.Context,
	productRepo orderRepo.ProductRepository,
	reservationRepo orderRepo.ReservationRepository,
	orderID string,
) error {
	reservations, err := reservationRepo.FindActiveByOrderID(ctx, orderID)
	if err != nil {
		return err
	}
	sortReservationsByProductID(reservations)
	for _, res := range reservations {
		if err := productRepo.ReleaseReservation(ctx, res.ProductID, res.Quantity); err != nil {
			return fmt.Errorf("release reservation %s: %w", res.ID, err)
		}
	}
	return reservationRepo.UpdateStatus(ctx, reservationIDs(reservations), model.ReservationStatusReleased)
}

func reservationIDs(rs []*model.StockReservation) []string {
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}
