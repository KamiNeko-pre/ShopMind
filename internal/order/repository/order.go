package repository

import (
	"context"

	"gorm.io/gorm/clause"

	"goshop/internal/order/domain"
	"goshop/internal/order/model"
	paymentModel "goshop/internal/payment/model"
	"goshop/pkg/dbs"
	"goshop/pkg/paging"
	"goshop/pkg/utils"
)

//go:generate mockery --name=OrderRepository
type OrderRepository interface {
	CreateOrder(ctx context.Context, userID string, lines []*model.OrderLine, couponCode string, discountAmount float64) (*model.Order, error)
	GetOrderByID(ctx context.Context, id string, preload bool) (*model.Order, error)
	GetOrderByIDForUpdate(ctx context.Context, id string) (*model.Order, error)
	GetMyOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error)
	GetAllOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error)
	UpdateOrder(ctx context.Context, order *model.Order) error
}

type orderRepo struct {
	db dbs.Database
}

func NewOrderRepository(db dbs.Database) OrderRepository {
	return &orderRepo{db: db}
}

func (r *orderRepo) CreateOrder(ctx context.Context, userID string, lines []*model.OrderLine, couponCode string, discountAmount float64) (*model.Order, error) {
	order := new(model.Order)

	var totalPrice float64
	for _, line := range lines {
		totalPrice += line.Price
	}
	order.TotalPrice = totalPrice
	order.DiscountAmount = discountAmount
	order.FinalPrice = totalPrice - discountAmount
	order.CouponCode = couponCode
	order.UserID = userID

	err := r.db.RunInTx(ctx, func(txDB dbs.Database) error {
		return createOrderWithDB(ctx, txDB, order, lines)
	})
	if err != nil {
		return nil, err
	}

	return order, nil
}

func createOrderWithDB(ctx context.Context, db dbs.Database, order *model.Order, lines []*model.OrderLine) error {
	// Create Order
	if err := db.Create(ctx, order); err != nil {
		return err
	}

	// Create order lines
	for _, line := range lines {
		line.OrderID = order.ID
	}
	if err := db.CreateInBatches(ctx, &lines, len(lines)); err != nil {
		return err
	}

	if err := utils.Copy(&order.Lines, &lines); err != nil {
		return err
	}
	return nil
}

func (r *orderRepo) GetOrderByID(ctx context.Context, id string, preload bool) (*model.Order, error) {
	var order model.Order
	opts := []dbs.FindOption{
		dbs.WithQuery(dbs.NewQuery("id = ? OR code = ?", id, id)),
	}
	if preload {
		opts = append(opts, dbs.WithPreload([]string{"Lines", "Lines.Product", "Refund"}))
	}

	if err := r.db.FindOne(ctx, &order, opts...); err != nil {
		return nil, err
	}

	return &order, nil
}

func (r *orderRepo) GetOrderByIDForUpdate(ctx context.Context, id string) (*model.Order, error) {
	ctx, cancel := context.WithTimeout(ctx, dbs.DatabaseTimeout)
	defer cancel()
	return LockOrder(ctx, r.db, id)
}

// LockOrder uses the caller's deadline when the transaction spans a provider request.
func LockOrder(ctx context.Context, txDB dbs.Database, id string) (*model.Order, error) {
	var order model.Order
	if err := txDB.GetDB().WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ?", id).
		First(&order).Error; err != nil {
		return nil, err
	}

	return &order, nil
}

func (r *orderRepo) GetMyOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error) {
	query := []dbs.Query{
		dbs.NewQuery("user_id = ?", req.UserID),
	}
	return r.listOrders(ctx, req, query, []string{"Lines", "Lines.Product"})
}

func (r *orderRepo) GetAllOrders(ctx context.Context, req *domain.ListOrderReq) ([]*model.Order, *paging.Pagination, error) {
	var query []dbs.Query
	if req.UserID != "" {
		query = append(query, dbs.NewQuery("user_id = ?", req.UserID))
	}
	if req.RefundNeedsAction {
		query = append(query, dbs.NewQuery(`EXISTS (
			SELECT 1 FROM payment_refunds
			WHERE order_id = orders.id AND status = ? AND resolved_at IS NULL
		)`, paymentModel.RefundStatusFailed))
	}
	return r.listOrders(ctx, req, query, []string{"User", "Lines", "Lines.Product", "Refund"})
}

func (r *orderRepo) listOrders(
	ctx context.Context,
	req *domain.ListOrderReq,
	query []dbs.Query,
	preloads []string,
) ([]*model.Order, *paging.Pagination, error) {
	if req.Code != "" {
		query = append(query, dbs.NewQuery("code = ?", req.Code))
	}
	if req.Status != "" {
		query = append(query, dbs.NewQuery("status = ?", req.Status))
	}

	// Default newest-first so a freshly-placed order shows up at the top of page 1.
	order := "created_at DESC"
	if req.OrderBy != "" {
		order = req.OrderBy
		if req.OrderDesc {
			order += " DESC"
		}
	}

	var total int64
	if err := r.db.Count(ctx, &model.Order{}, &total, dbs.WithQuery(query...)); err != nil {
		return nil, nil, err
	}

	pagination := paging.New(req.Page, req.Limit, total)

	var orders []*model.Order
	if err := r.db.Find(
		ctx,
		&orders,
		dbs.WithPreload(preloads),
		dbs.WithQuery(query...),
		dbs.WithLimit(int(pagination.Limit)),
		dbs.WithOffset(int(pagination.Skip)),
		dbs.WithOrder(order),
	); err != nil {
		return nil, nil, err
	}

	return orders, pagination, nil
}

func (r *orderRepo) UpdateOrder(ctx context.Context, order *model.Order) error {
	return r.db.Update(ctx, order)
}
