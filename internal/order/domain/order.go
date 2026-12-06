package domain

import (
	"time"

	"goshop/pkg/paging"
)

type OrderUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

type OrderRefund struct {
	Status   string            `json:"status"`
	Amount   int64             `json:"amount"`
	Currency string            `json:"currency"`
	Admin    *OrderRefundAdmin `json:"admin,omitempty"`
}

type OrderRefundAdmin struct {
	ID                  string     `json:"id"`
	ProviderRefundID    *string    `json:"provider_refund_id,omitempty"`
	ResolvedAt          *time.Time `json:"resolved_at,omitempty"`
	ResolutionReference *string    `json:"resolution_reference,omitempty"`
}

type Order struct {
	ID              string       `json:"id"`
	Code            string       `json:"code"`
	UserID          string       `json:"user_id"`
	User            *OrderUser   `json:"user,omitempty"`
	Lines           []*OrderLine `json:"lines"`
	TotalPrice      float64      `json:"total_price"`
	DiscountAmount  float64      `json:"discount_amount"`
	FinalPrice      float64      `json:"final_price"`
	CouponCode      string       `json:"coupon_code,omitempty"`
	ShippingAddress string       `json:"shipping_address,omitempty"`
	Note            string       `json:"note,omitempty"`
	Status          string       `json:"status"`
	Refund          *OrderRefund `json:"refund,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
	UpdatedAt       time.Time    `json:"updated_at"`
}

type OrderLine struct {
	ID        string  `json:"id"`
	ProductID string  `json:"product_id"`
	Product   Product `json:"product,omitempty"`
	Quantity  uint    `json:"quantity"`
	Price     float64 `json:"price"`
}

type PlaceOrderReq struct {
	UserID             string              `json:"user_id" validate:"required"`
	CouponCode         string              `json:"coupon_code,omitempty"`
	Lines              []PlaceOrderLineReq `json:"lines,omitempty" validate:"required,gt=0,lte=5,dive"`
	ShippingAddress    string              `json:"shipping_address,omitempty" validate:"omitempty,max=1000"`
	Note               string              `json:"note,omitempty" validate:"omitempty,max=2000"`
	IdempotencyKey     string              `json:"-"`
	ExpectedFinalPrice *float64            `json:"-"`
	MaxFinalPrice      *float64            `json:"-"`
}

type PlaceOrderLineReq struct {
	ProductID string `json:"product_id,omitempty" validate:"required"`
	Quantity  uint   `json:"quantity,omitempty" validate:"required"`
}

type ListOrderReq struct {
	UserID            string `json:"-"`
	Code              string `json:"code,omitempty" form:"code"`
	Status            string `json:"status,omitempty" form:"status"`
	Page              int64  `json:"-" form:"page"`
	Limit             int64  `json:"-" form:"limit"`
	OrderBy           string `json:"-" form:"order_by"`
	OrderDesc         bool   `json:"-" form:"order_desc"`
	RefundNeedsAction bool   `json:"refund_needs_action,omitempty" form:"refund_needs_action"`
}

type ListOrderRes struct {
	Orders     []*Order           `json:"orders,omitempty"`
	Pagination *paging.Pagination `json:"pagination,omitempty"`
}
