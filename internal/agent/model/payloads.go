package model

// PlaceOrderLinePayload represents a single SKU line inside a place_order proposal payload.
type PlaceOrderLinePayload struct {
	ProductID   string  `json:"product_id"`
	Quantity    int     `json:"quantity"`
	UnitPrice   float64 `json:"unit_price,omitempty"`
	ProductName string  `json:"product_name,omitempty"`
}

// PlaceOrderPayload is the typed JSON payload stored in agent_action_proposals.payload_json
// for action_type = "place_order".
type PlaceOrderPayload struct {
	Lines           []PlaceOrderLinePayload `json:"lines"`
	CouponCode      string                  `json:"coupon_code,omitempty"`
	ShippingAddress string                  `json:"shipping_address,omitempty"`
	Note            string                  `json:"note,omitempty"`
}

// RefundPaidOrderPayload is the typed JSON payload stored in agent_action_proposals.payload_json
// for action_type = "refund_paid_order".
type RefundPaidOrderPayload struct {
	OrderID      string  `json:"order_id"`
	OrderCode    string  `json:"order_code,omitempty"`
	Reason       string  `json:"reason"`
	RefundAmount float64 `json:"refund_amount"`
	Currency     string  `json:"currency,omitempty"`
}

// IssueCompCouponPayload is the typed JSON payload stored in agent_action_proposals.payload_json
// for action_type = "issue_compensation_coupon".
type IssueCompCouponPayload struct {
	OrderID        string  `json:"order_id"`
	OrderCode      string  `json:"order_code,omitempty"`
	TargetUserID   string  `json:"target_user_id"`
	DiscountType   string  `json:"discount_type"`
	DiscountValue  float64 `json:"discount_value"`
	MinOrderAmount float64 `json:"min_order_amount"`
	Reason         string  `json:"reason"`
	EvidenceID     string  `json:"evidence_id,omitempty"`
	ExternalURL    string  `json:"external_url,omitempty"`
	ExternalPrice  float64 `json:"external_price,omitempty"`
	ExternalSource string  `json:"external_source,omitempty"`
}
