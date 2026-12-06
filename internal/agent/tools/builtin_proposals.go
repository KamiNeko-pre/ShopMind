package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/solver"
	orderModel "goshop/internal/order/model"
	"goshop/pkg/apperror"
	"goshop/pkg/config"
)

const (
	ToolProposePlaceOrder      = "propose_place_order"
	ToolProposeRefundPaidOrder = "propose_refund_paid_order"
	ToolProposeIssueCompCoupon = "propose_issue_compensation_coupon"
)

// PlaceOrderDryRun captures pre-computed totals and optimization constraints so
// 409 INSUFFICIENT_STOCK replanning stays faithful to the original user constraints.
type PlaceOrderDryRun struct {
	Lines          []model.PlaceOrderLinePayload `json:"lines"`
	CouponCode     string                        `json:"coupon_code,omitempty"`
	TotalPrice     float64                       `json:"total_price"`
	DiscountAmount float64                       `json:"discount_amount"`
	FinalPrice     float64                       `json:"final_price"`
	FreeShipping   bool                          `json:"free_shipping"`
	Budget         float64                       `json:"budget,omitempty"`
	MinRating      float64                       `json:"min_rating,omitempty"`
	AvoidKeywords  []string                      `json:"avoid_keywords,omitempty"`
}

// BuiltinDeps bundles dependencies required to register the 7 built-in customer tools.
type BuiltinDeps struct {
	Config       config.Schema
	Retriever    CatalogRetriever
	Solver       BundleSolver
	Catalog      solver.CatalogReader
	Coupons      solver.CouponEvaluator
	Orders       OrderReader
	PriceFetcher ExternalPriceFetcher
	Proposals    agentRepo.ProposalRepository
}

// RegisterCustomerTools registers the 4 ReadOnlyTool and 3 ProposalTool implementations
// for customer sessions with physically isolated interfaces and pre-compiled JSON Schemas.
func RegisterCustomerTools(reg *Registry, deps BuiltinDeps) error {
	if reg == nil {
		return fmt.Errorf("%w: nil registry", ErrInvalidTool)
	}
	cfg := config.WithAgentDefaults(&deps.Config)

	readOnlyTools := []ReadOnlyTool{
		NewSearchCatalogAndReviewsTool(deps.Retriever),
		NewComputeOptimalBundleTool(deps.Solver),
		NewGetOrderDetailTool(deps.Orders),
		NewFetchExternalPriceTool(deps.PriceFetcher),
	}
	for _, t := range readOnlyTools {
		if err := reg.RegisterReadOnly(t); err != nil {
			return err
		}
	}

	proposalTools := []ProposalTool{
		NewProposePlaceOrderTool(cfg, deps.Catalog, deps.Coupons, deps.Proposals),
		NewProposeRefundPaidOrderTool(cfg, deps.Orders, deps.Proposals),
		NewProposeIssueCompCouponTool(cfg, deps.Orders, deps.Proposals),
	}
	for _, t := range proposalTools {
		if err := reg.RegisterProposal(t); err != nil {
			return err
		}
	}
	return nil
}

// ProposePlaceOrderTool validates SKU availability and coupon applicability, then persists
// a customer-confirmable pending_approval place_order proposal without mutating orders/stock/coupons.
type ProposePlaceOrderTool struct {
	cfg       config.Schema
	catalog   solver.CatalogReader
	coupons   solver.CouponEvaluator
	proposals agentRepo.ProposalRepository
}

// NewProposePlaceOrderTool constructs the propose_place_order proposal tool.
func NewProposePlaceOrderTool(
	cfg config.Schema,
	catalog solver.CatalogReader,
	coupons solver.CouponEvaluator,
	proposals agentRepo.ProposalRepository,
) *ProposePlaceOrderTool {
	return &ProposePlaceOrderTool{
		cfg:       config.WithAgentDefaults(&cfg),
		catalog:   catalog,
		coupons:   coupons,
		proposals: proposals,
	}
}

func (t *ProposePlaceOrderTool) Name() string { return ToolProposePlaceOrder }
func (t *ProposePlaceOrderTool) Description() string {
	return "Validate real-time stock and optional coupon discount, then create a pending_approval place_order proposal card for the customer to confirm."
}
func (t *ProposePlaceOrderTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *ProposePlaceOrderTool) IsProposal() bool       { return true }
func (t *ProposePlaceOrderTool) InputSchema() map[string]any {
	maxLines := t.cfg.AgentMaxBundleLines
	if maxLines <= 0 {
		maxLines = solver.DefaultMaxBundleLines
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"lines"},
		"properties": map[string]any{
			"lines": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": maxLines,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"product_id", "quantity"},
					"properties": map[string]any{
						"product_id": map[string]any{"type": "string", "minLength": 1},
						"quantity":   map[string]any{"type": "integer", "minimum": 1},
					},
				},
			},
			"coupon_code":      map[string]any{"type": "string"},
			"shipping_address": map[string]any{"type": "string"},
			"note":             map[string]any{"type": "string"},
			"budget":           map[string]any{"type": "number", "exclusiveMinimum": 0},
			"min_rating":       map[string]any{"type": "number", "minimum": 0, "maximum": 5},
			"avoid_keywords": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
	}
}

type proposePlaceOrderArgs struct {
	Lines []struct {
		ProductID string `json:"product_id"`
		Quantity  int    `json:"quantity"`
	} `json:"lines"`
	CouponCode      string   `json:"coupon_code,omitempty"`
	ShippingAddress string   `json:"shipping_address,omitempty"`
	Note            string   `json:"note,omitempty"`
	Budget          float64  `json:"budget,omitempty"`
	MinRating       float64  `json:"min_rating,omitempty"`
	AvoidKeywords   []string `json:"avoid_keywords,omitempty"`
}

func (t *ProposePlaceOrderTool) Propose(ctx context.Context, tctx ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.catalog == nil || t.proposals == nil {
		return nil, errors.New("propose_place_order: dependencies not configured")
	}
	if strings.TrimSpace(tctx.ActorUserID) == "" || strings.TrimSpace(tctx.SessionID) == "" {
		return nil, apperror.ErrUnauthorized
	}

	var args proposePlaceOrderArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode propose_place_order args: %w", err)
	}

	maxLines := t.cfg.AgentMaxBundleLines
	if maxLines <= 0 {
		maxLines = solver.DefaultMaxBundleLines
	}
	if len(args.Lines) == 0 || len(args.Lines) > maxLines {
		return nil, fmt.Errorf("lines count must be between 1 and %d, got %d", maxLines, len(args.Lines))
	}

	seen := make(map[string]struct{}, len(args.Lines))
	payloadLines := make([]model.PlaceOrderLinePayload, 0, len(args.Lines))
	totalPrice := 0.0

	for _, item := range args.Lines {
		pid := strings.TrimSpace(item.ProductID)
		if pid == "" {
			return nil, errors.New("product_id must not be empty")
		}
		if item.Quantity <= 0 {
			return nil, fmt.Errorf("quantity for product %s must be positive", pid)
		}
		if _, dup := seen[pid]; dup {
			return nil, fmt.Errorf("duplicate product_id %s in order lines", pid)
		}
		seen[pid] = struct{}{}

		prod, err := t.catalog.GetProductByID(ctx, pid)
		if err != nil {
			return nil, fmt.Errorf("product %s lookup failed: %w", pid, err)
		}
		if !prod.Active {
			return nil, fmt.Errorf("product %s (%s) is inactive and cannot be ordered", prod.ID, prod.Name)
		}
		avail := prod.AvailableStock()
		if avail < item.Quantity {
			return nil, fmt.Errorf("insufficient stock for product %s (%s): available %d, requested %d", prod.ID, prod.Name, avail, item.Quantity)
		}
		if !solver.MatchesCatalogPreferences(*prod, args.MinRating, args.AvoidKeywords) {
			return nil, fmt.Errorf("product %s does not meet the requested rating or keyword constraints", prod.ID)
		}

		lineTotal := roundCents(prod.Price * float64(item.Quantity))
		totalPrice = roundCents(totalPrice + lineTotal)
		payloadLines = append(payloadLines, model.PlaceOrderLinePayload{
			ProductID:   prod.ID,
			Quantity:    item.Quantity,
			UnitPrice:   prod.Price,
			ProductName: prod.Name,
		})
	}

	couponCode := strings.TrimSpace(args.CouponCode)
	discountAmount := 0.0
	if couponCode != "" {
		if t.coupons == nil {
			return nil, errors.New("propose_place_order: coupon evaluator is not configured")
		}
		discount, coupon, err := t.coupons.ApplyForUser(ctx, couponCode, tctx.ActorUserID, totalPrice)
		if err != nil {
			return nil, fmt.Errorf("coupon %q cannot be applied: %w", couponCode, err)
		}
		discountAmount = roundCents(discount)
		if coupon != nil && coupon.Code != "" {
			couponCode = coupon.Code
		}
	}

	finalPrice := roundCents(totalPrice - discountAmount)
	if finalPrice < 0 {
		finalPrice = 0
	}

	budget := args.Budget
	if budget > 0 && finalPrice > budget {
		return nil, fmt.Errorf("the quoted total %.2f exceeds the requested budget %.2f", finalPrice, budget)
	}
	if budget <= 0 {
		budget = finalPrice
		if budget <= 0 {
			budget = totalPrice
		}
	}

	payload := model.PlaceOrderPayload{
		Lines:           payloadLines,
		CouponCode:      couponCode,
		ShippingAddress: strings.TrimSpace(args.ShippingAddress),
		Note:            strings.TrimSpace(args.Note),
	}
	dryRun := PlaceOrderDryRun{
		Lines:          payloadLines,
		CouponCode:     couponCode,
		TotalPrice:     totalPrice,
		DiscountAmount: discountAmount,
		FinalPrice:     finalPrice,
		FreeShipping:   true,
		Budget:         budget,
		MinRating:      args.MinRating,
		AvoidKeywords:  args.AvoidKeywords,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	dryRunBytes, err := json.Marshal(dryRun)
	if err != nil {
		return nil, err
	}

	proposal := &model.AgentActionProposal{
		SessionID:           tctx.SessionID,
		TraceID:             strPtrOrNil(tctx.TraceID),
		ActorUserID:         tctx.ActorUserID,
		RequiredRole:        model.RequiredRoleCustomer,
		ActionType:          model.ActionTypePlaceOrder,
		ExpectedOrderStatus: "",
		PayloadJSON:         payloadBytes,
		DryRunResultJSON:    dryRunBytes,
		Status:              model.ProposalStatusPending,
		ExpiresAt:           time.Now().UTC().Add(time.Duration(t.cfg.AgentProposalTTLMinutes) * time.Minute),
	}
	if err := t.proposals.Create(ctx, proposal); err != nil {
		return nil, err
	}

	summaryBytes, err := json.Marshal(map[string]any{
		"proposal_id":     proposal.ID,
		"action_type":     proposal.ActionType,
		"required_role":   proposal.RequiredRole,
		"status":          proposal.Status,
		"expires_at":      proposal.ExpiresAt.UTC(),
		"total_price":     totalPrice,
		"discount_amount": discountAmount,
		"final_price":     finalPrice,
		"free_shipping":   true,
		"coupon_code":     couponCode,
		"lines":           payloadLines,
	})
	if err != nil {
		return nil, err
	}

	return &ToolResult{
		Content:    string(summaryBytes),
		ProposalID: proposal.ID,
		Proposal:   proposal,
		Metadata: map[string]any{
			"action_type":   proposal.ActionType,
			"required_role": proposal.RequiredRole,
			"final_price":   finalPrice,
		},
	}, nil
}

// ProposeRefundPaidOrderTool verifies order ownership and status=='paid', snapshots
// updated_at/status, and persists an admin-approval refund_paid_order proposal.
type ProposeRefundPaidOrderTool struct {
	cfg       config.Schema
	orders    OrderReader
	proposals agentRepo.ProposalRepository
}

// NewProposeRefundPaidOrderTool constructs the propose_refund_paid_order proposal tool.
func NewProposeRefundPaidOrderTool(
	cfg config.Schema,
	orders OrderReader,
	proposals agentRepo.ProposalRepository,
) *ProposeRefundPaidOrderTool {
	return &ProposeRefundPaidOrderTool{
		cfg:       config.WithAgentDefaults(&cfg),
		orders:    orders,
		proposals: proposals,
	}
}

func (t *ProposeRefundPaidOrderTool) Name() string { return ToolProposeRefundPaidOrder }
func (t *ProposeRefundPaidOrderTool) Description() string {
	return "Verify a customer's paid order and submit a refund_paid_order proposal for admin approval (cannot be self-confirmed by customer)."
}
func (t *ProposeRefundPaidOrderTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *ProposeRefundPaidOrderTool) IsProposal() bool       { return true }
func (t *ProposeRefundPaidOrderTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"order_id", "reason"},
		"properties": map[string]any{
			"order_id": map[string]any{"type": "string", "minLength": 1},
			"reason":   map[string]any{"type": "string", "minLength": 1},
		},
	}
}

type proposeRefundArgs struct {
	OrderID string `json:"order_id"`
	Reason  string `json:"reason"`
}

func (t *ProposeRefundPaidOrderTool) Propose(ctx context.Context, tctx ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.orders == nil || t.proposals == nil {
		return nil, errors.New("propose_refund_paid_order: dependencies not configured")
	}
	if strings.TrimSpace(tctx.ActorUserID) == "" || strings.TrimSpace(tctx.SessionID) == "" {
		return nil, apperror.ErrUnauthorized
	}

	var args proposeRefundArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode propose_refund_paid_order args: %w", err)
	}
	orderID := strings.TrimSpace(args.OrderID)
	reason := strings.TrimSpace(args.Reason)
	if orderID == "" || reason == "" {
		return nil, errors.New("order_id and reason are required")
	}

	order, err := t.orders.GetOrderForActor(ctx, orderID, tctx.ActorUserID, tctx.ActorRole)
	if err != nil {
		return nil, err
	}
	if order.Status != orderModel.OrderStatusPaid {
		return nil, fmt.Errorf("only paid orders can be proposed for refund; order %s status is %s", order.ID, order.Status)
	}

	expectedUpdatedAt := order.UpdatedAt.UTC()
	payload := model.RefundPaidOrderPayload{
		OrderID:      order.ID,
		OrderCode:    order.Code,
		Reason:       reason,
		RefundAmount: order.FinalPrice,
		Currency:     "USD",
	}
	dryRun := map[string]any{
		"order_id":                  order.ID,
		"order_code":                order.Code,
		"refund_amount":             order.FinalPrice,
		"currency":                  "USD",
		"expected_order_status":     string(order.Status),
		"expected_order_updated_at": expectedUpdatedAt,
		"reason":                    reason,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	dryRunBytes, err := json.Marshal(dryRun)
	if err != nil {
		return nil, err
	}

	oid := order.ID
	proposal := &model.AgentActionProposal{
		SessionID:              tctx.SessionID,
		TraceID:                strPtrOrNil(tctx.TraceID),
		ActorUserID:            tctx.ActorUserID,
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeRefundPaidOrder,
		OrderID:                &oid,
		ExpectedOrderStatus:    string(order.Status),
		ExpectedOrderUpdatedAt: &expectedUpdatedAt,
		PayloadJSON:            payloadBytes,
		DryRunResultJSON:       dryRunBytes,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(time.Duration(t.cfg.AgentProposalTTLMinutes) * time.Minute),
	}
	if err := t.proposals.Create(ctx, proposal); err != nil {
		return nil, err
	}

	summaryBytes, err := json.Marshal(map[string]any{
		"proposal_id":   proposal.ID,
		"action_type":   proposal.ActionType,
		"required_role": proposal.RequiredRole,
		"status":        proposal.Status,
		"order_id":      order.ID,
		"order_code":    order.Code,
		"refund_amount": order.FinalPrice,
		"expires_at":    proposal.ExpiresAt.UTC(),
	})
	if err != nil {
		return nil, err
	}

	return &ToolResult{
		Content:    string(summaryBytes),
		ProposalID: proposal.ID,
		Proposal:   proposal,
		Metadata: map[string]any{
			"action_type":   proposal.ActionType,
			"required_role": proposal.RequiredRole,
			"order_id":      order.ID,
		},
	}, nil
}

// ProposeIssueCompCouponTool verifies a customer's paid/in-progress/done order and submits
// an admin-approval compensation coupon proposal guarded against per-order duplicates.
type ProposeIssueCompCouponTool struct {
	cfg       config.Schema
	orders    OrderReader
	proposals agentRepo.ProposalRepository
}

// NewProposeIssueCompCouponTool constructs the propose_issue_compensation_coupon proposal tool.
func NewProposeIssueCompCouponTool(
	cfg config.Schema,
	orders OrderReader,
	proposals agentRepo.ProposalRepository,
) *ProposeIssueCompCouponTool {
	return &ProposeIssueCompCouponTool{
		cfg:       config.WithAgentDefaults(&cfg),
		orders:    orders,
		proposals: proposals,
	}
}

func (t *ProposeIssueCompCouponTool) Name() string { return ToolProposeIssueCompCoupon }
func (t *ProposeIssueCompCouponTool) Description() string {
	return "Verify an eligible paid/in-progress/done order owned by the customer (call get_order_detail first; never call for other users' orders or pending/cancelled orders) and submit a pending_approval issue_compensation_coupon proposal for admin review (does not issue a coupon directly; at most one per order). If an external URL is provided, call fetch_external_price_via_gorelay first to attach evidence; if no external link or specific amount is provided, still submit using the standard pending tier: discount_type=\"fixed\", discount_value=min(20, max(10, round(order.final_price*0.2)), order.final_price), min_order_amount=50, with reason noting pending merchant verification."
}
func (t *ProposeIssueCompCouponTool) AllowedRoles() []string { return []string{RoleCustomer} }
func (t *ProposeIssueCompCouponTool) IsProposal() bool       { return true }
func (t *ProposeIssueCompCouponTool) InputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"order_id", "discount_type", "discount_value", "reason"},
		"properties": map[string]any{
			"order_id": map[string]any{"type": "string", "minLength": 1},
			"discount_type": map[string]any{
				"type": "string",
				"enum": []string{string(orderModel.DiscountTypeFixed), string(orderModel.DiscountTypePercentage)},
			},
			"discount_value": map[string]any{
				"type":             "number",
				"exclusiveMinimum": 0,
			},
			"min_order_amount": map[string]any{
				"type":    "number",
				"minimum": 0,
			},
			"reason":          map[string]any{"type": "string", "minLength": 1},
			"evidence_id":     map[string]any{"type": "string"},
			"external_url":    map[string]any{"type": "string"},
			"external_price":  map[string]any{"type": "number", "minimum": 0},
			"external_source": map[string]any{"type": "string"},
		},
	}
}

type proposeIssueCompCouponArgs struct {
	OrderID        string  `json:"order_id"`
	DiscountType   string  `json:"discount_type"`
	DiscountValue  float64 `json:"discount_value"`
	MinOrderAmount float64 `json:"min_order_amount,omitempty"`
	Reason         string  `json:"reason"`
	EvidenceID     string  `json:"evidence_id,omitempty"`
	ExternalURL    string  `json:"external_url,omitempty"`
	ExternalPrice  float64 `json:"external_price,omitempty"`
	ExternalSource string  `json:"external_source,omitempty"`
}

func (t *ProposeIssueCompCouponTool) Propose(ctx context.Context, tctx ToolContext, rawArgs json.RawMessage) (*ToolResult, error) {
	if t == nil || t.orders == nil || t.proposals == nil {
		return nil, errors.New("propose_issue_compensation_coupon: dependencies not configured")
	}
	if strings.TrimSpace(tctx.ActorUserID) == "" || strings.TrimSpace(tctx.SessionID) == "" {
		return nil, apperror.ErrUnauthorized
	}

	var args proposeIssueCompCouponArgs
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, fmt.Errorf("decode propose_issue_compensation_coupon args: %w", err)
	}
	orderID := strings.TrimSpace(args.OrderID)
	reason := strings.TrimSpace(args.Reason)
	if orderID == "" || reason == "" {
		return nil, errors.New("order_id and reason are required")
	}

	discountType := orderModel.DiscountType(strings.TrimSpace(args.DiscountType))
	if discountType != orderModel.DiscountTypeFixed && discountType != orderModel.DiscountTypePercentage {
		return nil, fmt.Errorf("unsupported discount_type %q", args.DiscountType)
	}
	if args.DiscountValue <= 0 {
		return nil, errors.New("discount_value must be positive")
	}
	if discountType == orderModel.DiscountTypePercentage && args.DiscountValue > 100 {
		return nil, errors.New("percentage discount_value cannot exceed 100")
	}

	order, err := t.orders.GetOrderForActor(ctx, orderID, tctx.ActorUserID, tctx.ActorRole)
	if err != nil {
		return nil, err
	}
	switch order.Status {
	case orderModel.OrderStatusPaid, orderModel.OrderStatusInProgress, orderModel.OrderStatusDone:
	default:
		return nil, fmt.Errorf("compensation coupon requires order status paid, in-progress, or done; order %s status is %s", order.ID, order.Status)
	}
	if discountType == orderModel.DiscountTypeFixed && order.FinalPrice > 0 && args.DiscountValue > order.FinalPrice {
		return nil, fmt.Errorf("fixed compensation coupon discount_value %.2f cannot exceed order final_price %.2f", args.DiscountValue, order.FinalPrice)
	}

	expectedUpdatedAt := order.UpdatedAt.UTC()
	payload := model.IssueCompCouponPayload{
		OrderID:        order.ID,
		OrderCode:      order.Code,
		TargetUserID:   tctx.ActorUserID,
		DiscountType:   string(discountType),
		DiscountValue:  roundCents(args.DiscountValue),
		MinOrderAmount: roundCents(args.MinOrderAmount),
		Reason:         reason,
		EvidenceID:     strings.TrimSpace(args.EvidenceID),
		ExternalURL:    strings.TrimSpace(args.ExternalURL),
		ExternalPrice:  roundCents(args.ExternalPrice),
		ExternalSource: strings.TrimSpace(args.ExternalSource),
	}
	dryRun := map[string]any{
		"order_id":                  order.ID,
		"order_code":                order.Code,
		"target_user_id":            tctx.ActorUserID,
		"discount_type":             payload.DiscountType,
		"discount_value":            payload.DiscountValue,
		"min_order_amount":          payload.MinOrderAmount,
		"expected_order_status":     string(order.Status),
		"expected_order_updated_at": expectedUpdatedAt,
		"evidence_id":               payload.EvidenceID,
		"external_url":              payload.ExternalURL,
		"external_price":            payload.ExternalPrice,
		"external_source":           payload.ExternalSource,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	dryRunBytes, err := json.Marshal(dryRun)
	if err != nil {
		return nil, err
	}

	oid := order.ID
	proposal := &model.AgentActionProposal{
		SessionID:              tctx.SessionID,
		TraceID:                strPtrOrNil(tctx.TraceID),
		ActorUserID:            tctx.ActorUserID,
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeIssueCompCoupon,
		OrderID:                &oid,
		ExpectedOrderStatus:    string(order.Status),
		ExpectedOrderUpdatedAt: &expectedUpdatedAt,
		PayloadJSON:            payloadBytes,
		DryRunResultJSON:       dryRunBytes,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(time.Duration(t.cfg.AgentProposalTTLMinutes) * time.Minute),
	}
	if err := t.proposals.Create(ctx, proposal); err != nil {
		if errors.Is(err, agentRepo.ErrDuplicateCompensationProposal) {
			return nil, fmt.Errorf("%w: order %s already has a pending or executed compensation coupon proposal", agentRepo.ErrDuplicateCompensationProposal, order.ID)
		}
		return nil, err
	}

	summaryBytes, err := json.Marshal(map[string]any{
		"proposal_id":    proposal.ID,
		"action_type":    proposal.ActionType,
		"required_role":  proposal.RequiredRole,
		"status":         proposal.Status,
		"order_id":       order.ID,
		"order_code":     order.Code,
		"discount_type":  payload.DiscountType,
		"discount_value": payload.DiscountValue,
		"expires_at":     proposal.ExpiresAt.UTC(),
	})
	if err != nil {
		return nil, err
	}

	return &ToolResult{
		Content:    string(summaryBytes),
		ProposalID: proposal.ID,
		Proposal:   proposal,
		Metadata: map[string]any{
			"action_type":   proposal.ActionType,
			"required_role": proposal.RequiredRole,
			"order_id":      order.ID,
		},
	}, nil
}

func strPtrOrNil(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
