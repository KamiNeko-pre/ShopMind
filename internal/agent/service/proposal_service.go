package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quangdangfit/gocommon/logger"
	"google.golang.org/grpc/codes"
	"gorm.io/gorm"

	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/solver"
	"goshop/internal/agent/tools"
	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentRepo "goshop/internal/payment/repository"
	"goshop/pkg/apperror"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
)

const compensationCouponTTLDays = 30

var (
	// ErrProposalExpired indicates a proposal's expires_at passed before confirmation.
	ErrProposalExpired = apperror.New(
		"PROPOSAL_EXPIRED",
		"Proposal has expired",
		http.StatusConflict,
		codes.FailedPrecondition,
	)
	// ErrOrderStateDrifted indicates the target order status or updated_at changed after proposal creation.
	ErrOrderStateDrifted = apperror.New(
		"ORDER_STATE_DRIFTED",
		"Order state drifted since proposal creation",
		http.StatusConflict,
		codes.FailedPrecondition,
	)
	// ErrProposalConflict indicates the proposal is no longer in pending_approval status.
	ErrProposalConflict = apperror.New(
		"PROPOSAL_CONFLICT",
		"Proposal cannot be modified in its current status",
		http.StatusConflict,
		codes.FailedPrecondition,
	)
)

// InsufficientStockConflictError carries the 409 INSUFFICIENT_STOCK details plus an optional
// automatically replanned pending_approval place_order proposal within constraints.
type InsufficientStockConflictError struct {
	ProductID      string                     `json:"product_id"`
	Requested      int                        `json:"requested"`
	ReplanProposal *model.AgentActionProposal `json:"replan_proposal,omitempty"`
	ReplanSolution *solver.BundleSolution     `json:"replan_solution,omitempty"`
	ReplanError    string                     `json:"replan_error,omitempty"`
	Message        string                     `json:"message"`
}

func (e *InsufficientStockConflictError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("insufficient stock for product %s (requested %d)", e.ProductID, e.Requested)
}

func (e *InsufficientStockConflictError) Unwrap() error {
	return apperror.ErrConflict
}

// StockReplanner abstracts solver.Solver.ReplanAfterInsufficientStock for testability.
type StockReplanner interface {
	ReplanAfterInsufficientStock(ctx context.Context, input solver.ReplanInput) (*solver.BundleSolution, error)
}

// ConfirmProposalResult captures the committed proposal execution outcome or idempotent replay.
type ConfirmProposalResult struct {
	Proposal      *model.AgentActionProposal  `json:"proposal"`
	Replayed      bool                        `json:"replayed"`
	Order         *orderModel.Order           `json:"order,omitempty"`
	PaymentRefund *paymentModel.PaymentRefund `json:"payment_refund,omitempty"`
	Coupon        *orderModel.Coupon          `json:"coupon,omitempty"`
}

type storedConfirmResult struct {
	Order         *orderModel.Order           `json:"order,omitempty"`
	PaymentRefund *paymentModel.PaymentRefund `json:"payment_refund,omitempty"`
	Coupon        *orderModel.Coupon          `json:"coupon,omitempty"`
}

type storedProposalConflict struct {
	Stock        *InsufficientStockConflictError `json:"stock,omitempty"`
	QuoteMessage string                          `json:"quote_message,omitempty"`
}

// ProposalService manages HITL proposal confirmation, rejection, admin queue listing, and trace reads.
type ProposalService interface {
	ConfirmProposal(ctx context.Context, proposalID, actorID, actorRole, idempotencyKey string) (*ConfirmProposalResult, error)
	RejectProposal(ctx context.Context, proposalID, actorID, actorRole, reason string) (*model.AgentActionProposal, error)
	ListAdminProposals(ctx context.Context, status string, limit, offset int) ([]*model.AgentActionProposal, int64, error)
	ListTraces(ctx context.Context, limit, offset int) ([]*model.AgentTrace, int64, error)
	GetTraceWithSpans(ctx context.Context, traceID string) (*model.AgentTrace, []*model.AgentSpan, error)
}

type proposalService struct {
	cfg             config.Schema
	db              dbs.Database
	proposalRepo    agentRepo.ProposalRepository
	sessionRepo     agentRepo.SessionRepository
	traceRepo       agentRepo.TraceRepository
	orderSvc        orderSvc.OrderService
	replanner       StockReplanner
	catalog         solver.CatalogReader
	txOrderRepoFn   func(txDB dbs.Database) orderRepo.OrderRepository
	txPaymentRepoFn func(txDB dbs.Database) paymentRepo.PaymentRepository
	txCouponRepoFn  func(txDB dbs.Database) orderRepo.CouponRepository
}

// ProposalServiceDeps holds dependencies for NewProposalService.
type ProposalServiceDeps struct {
	Config       config.Schema
	DB           dbs.Database
	ProposalRepo agentRepo.ProposalRepository
	SessionRepo  agentRepo.SessionRepository
	TraceRepo    agentRepo.TraceRepository
	OrderSvc     orderSvc.OrderService
	Replanner    StockReplanner
	Catalog      solver.CatalogReader
}

// NewProposalService constructs a ProposalService with zero-safe Table 2.5 config defaults.
func NewProposalService(deps ProposalServiceDeps) ProposalService {
	return &proposalService{
		cfg:          config.WithAgentDefaults(&deps.Config),
		db:           deps.DB,
		proposalRepo: deps.ProposalRepo,
		sessionRepo:  deps.SessionRepo,
		traceRepo:    deps.TraceRepo,
		orderSvc:     deps.OrderSvc,
		replanner:    deps.Replanner,
		catalog:      deps.Catalog,
		txOrderRepoFn: func(txDB dbs.Database) orderRepo.OrderRepository {
			return orderRepo.NewOrderRepository(txDB)
		},
		txPaymentRepoFn: func(txDB dbs.Database) paymentRepo.PaymentRepository {
			return paymentRepo.NewPaymentRepository(txDB)
		},
		txCouponRepoFn: func(txDB dbs.Database) orderRepo.CouponRepository {
			return orderRepo.NewCouponRepository(txDB)
		},
	}
}

func (s *proposalService) ConfirmProposal(
	ctx context.Context,
	proposalID, actorID, actorRole, idempotencyKey string,
) (*ConfirmProposalResult, error) {
	proposalID = strings.TrimSpace(proposalID)
	actorID = strings.TrimSpace(actorID)
	actorRole = strings.TrimSpace(actorRole)
	idempotencyKey = strings.TrimSpace(idempotencyKey)

	if proposalID == "" {
		return nil, apperror.WrapMessage(apperror.ErrBadRequest, nil, "proposal_id is required")
	}
	if actorID == "" {
		return nil, apperror.ErrUnauthorized
	}
	if idempotencyKey == "" {
		return nil, apperror.WrapMessage(apperror.ErrBadRequest, nil, "idempotency_key is required")
	}

	var (
		lockedProposal *model.AgentActionProposal
		result         *ConfirmProposalResult
		terminalErr    error
		replayed       bool
	)

	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		var err error
		// Lock order 1: agent_action_proposals (FOR UPDATE).
		lockedProposal, err = s.proposalRepo.GetByIDForUpdate(ctx, txDB, proposalID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.Wrap(apperror.ErrNotFound, err)
			}
			return err
		}

		// Role & ownership authorization gate MUST run before idempotency replay or
		// status disclosure so unauthorized callers never leak proposal state/results.
		switch lockedProposal.RequiredRole {
		case model.RequiredRoleAdmin:
			if actorRole != model.RequiredRoleAdmin {
				return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "admin role required to confirm this proposal")
			}
		case model.RequiredRoleCustomer:
			if actorID != lockedProposal.ActorUserID {
				return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "cannot confirm another user's proposal")
			}
		default:
			return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "unsupported required_role")
		}

		// Idempotent replay: same proposal + same confirm_idempotency_key after executed -> 0 writes.
		if lockedProposal.Status == model.ProposalStatusExecuted &&
			lockedProposal.ConfirmIdempotencyKey != nil &&
			*lockedProposal.ConfirmIdempotencyKey == idempotencyKey {
			replayed = true
			result = decodeReplayResult(lockedProposal)
			return nil
		}
		if conflict := replayProposalConflict(lockedProposal, idempotencyKey); conflict != nil {
			terminalErr = conflict
			return nil
		}

		if lockedProposal.Status != model.ProposalStatusPending {
			return apperror.WrapMessage(
				ErrProposalConflict,
				ErrProposalConflict,
				fmt.Sprintf("proposal status is %s, expected pending_approval", lockedProposal.Status),
			)
		}

		now := time.Now().UTC()
		if now.After(lockedProposal.ExpiresAt) {
			lockedProposal.Status = model.ProposalStatusExpired
			msg := "proposal expired before confirmation"
			lockedProposal.ErrorMessage = &msg
			if err := s.proposalRepo.UpdateInTx(ctx, txDB, lockedProposal); err != nil {
				return err
			}
			terminalErr = ErrProposalExpired
			return nil
		}

		// For post-purchase actions, acquire orders (FOR UPDATE) next in global lock order
		// and check status + updated_at drift before executing downstream mutations.
		if lockedProposal.ActionType == model.ActionTypeRefundPaidOrder ||
			lockedProposal.ActionType == model.ActionTypeIssueCompCoupon {
			if lockedProposal.OrderID == nil || strings.TrimSpace(*lockedProposal.OrderID) == "" {
				return apperror.WrapMessage(apperror.ErrBadRequest, nil, "post-purchase proposal missing order_id")
			}

			txOrderRepo := s.txOrderRepoFn(txDB)
			lockedOrder, err := txOrderRepo.GetOrderByIDForUpdate(ctx, *lockedProposal.OrderID)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					lockedProposal.Status = model.ProposalStatusConflicted
					msg := fmt.Sprintf("order %s no longer exists", *lockedProposal.OrderID)
					lockedProposal.ErrorMessage = &msg
					if upErr := s.proposalRepo.UpdateInTx(ctx, txDB, lockedProposal); upErr != nil {
						return upErr
					}
					terminalErr = ErrOrderStateDrifted
					return nil
				}
				return err
			}

			if isOrderDrifted(lockedOrder, lockedProposal) {
				lockedProposal.Status = model.ProposalStatusConflicted
				msg := fmt.Sprintf(
					"order %s state drifted (expected status=%s, actual=%s)",
					lockedOrder.ID, lockedProposal.ExpectedOrderStatus, lockedOrder.Status,
				)
				lockedProposal.ErrorMessage = &msg
				if upErr := s.proposalRepo.UpdateInTx(ctx, txDB, lockedProposal); upErr != nil {
					return upErr
				}
				terminalErr = ErrOrderStateDrifted
				return nil
			}
		}

		var stored storedConfirmResult
		switch lockedProposal.ActionType {
		case model.ActionTypePlaceOrder:
			order, err := s.executePlaceOrderInTx(ctx, txDB, lockedProposal)
			if err != nil {
				if errors.Is(err, orderSvc.ErrQuoteChanged) {
					terminalErr = err
					return s.saveProposalConflict(ctx, txDB, lockedProposal, idempotencyKey,
						storedProposalConflict{QuoteMessage: err.Error()}, err.Error())
				}
				return err
			}
			stored.Order = order

		case model.ActionTypeRefundPaidOrder:
			order, refund, err := s.executeRefundPaidOrderInTx(ctx, txDB, lockedProposal, idempotencyKey)
			if err != nil {
				return err
			}
			stored.Order = order
			stored.PaymentRefund = refund

		case model.ActionTypeIssueCompCoupon:
			coupon, err := s.executeIssueCompCouponInTx(ctx, txDB, lockedProposal, now)
			if err != nil {
				return err
			}
			stored.Coupon = coupon

		default:
			return apperror.WrapMessage(apperror.ErrBadRequest, nil, fmt.Sprintf("unsupported action_type %q", lockedProposal.ActionType))
		}

		resultBytes, err := json.Marshal(stored)
		if err != nil {
			return err
		}

		confirmedAt := time.Now().UTC()
		lockedProposal.Status = model.ProposalStatusExecuted
		lockedProposal.ConfirmedBy = &actorID
		lockedProposal.ConfirmedAt = &confirmedAt
		lockedProposal.ConfirmIdempotencyKey = &idempotencyKey
		lockedProposal.ResultJSON = resultBytes
		lockedProposal.ErrorMessage = nil

		if err := s.proposalRepo.UpdateInTx(ctx, txDB, lockedProposal); err != nil {
			if isUniqueConstraintErr(err, "idx_agent_proposals_idempotency_key") {
				return apperror.WrapMessage(ErrProposalConflict, err, "idempotency_key already used by another proposal")
			}
			return err
		}

		result = &ConfirmProposalResult{
			Proposal:      lockedProposal,
			Replayed:      false,
			Order:         stored.Order,
			PaymentRefund: stored.PaymentRefund,
			Coupon:        stored.Coupon,
		}

		testFaultPoint("before_commit")
		return nil
	})

	if txErr != nil {
		var stockErr *orderSvc.InsufficientStockError
		if errors.As(txErr, &stockErr) || errors.Is(txErr, orderRepo.ErrInsufficientStock) {
			return nil, s.handleInsufficientStockConflict(ctx, proposalID, idempotencyKey, stockErr)
		}
		return nil, txErr
	}

	if terminalErr != nil {
		s.bestEffortSyncSessionAfterConfirm(lockedProposal, nil)
		return nil, terminalErr
	}

	if !replayed {
		testFaultPoint("after_commit")
	}
	s.bestEffortSyncSessionAfterConfirm(lockedProposal, result)

	return result, nil
}

func (s *proposalService) executePlaceOrderInTx(
	ctx context.Context,
	txDB dbs.Database,
	proposal *model.AgentActionProposal,
) (*orderModel.Order, error) {
	var payload model.PlaceOrderPayload
	if err := json.Unmarshal(proposal.PayloadJSON, &payload); err != nil {
		return nil, fmt.Errorf("decode place_order payload: %w", err)
	}
	var quote struct {
		FinalPrice *float64 `json:"final_price"`
		Budget     *float64 `json:"budget"`
	}
	if len(proposal.DryRunResultJSON) > 0 {
		if err := json.Unmarshal(proposal.DryRunResultJSON, &quote); err != nil {
			return nil, fmt.Errorf("decode place_order quote: %w", err)
		}
	}
	if quote.Budget != nil && *quote.Budget <= 0 {
		quote.Budget = nil
	}
	reqLines := make([]domain.PlaceOrderLineReq, 0, len(payload.Lines))
	for _, l := range payload.Lines {
		if l.Quantity <= 0 {
			return nil, apperror.WrapMessage(apperror.ErrBadRequest, nil, "line quantity must be positive")
		}
		reqLines = append(reqLines, domain.PlaceOrderLineReq{
			ProductID: l.ProductID,
			Quantity:  uint(l.Quantity),
		})
	}
	return s.orderSvc.PlaceOrderInTx(ctx, txDB, &domain.PlaceOrderReq{
		UserID:             proposal.ActorUserID,
		CouponCode:         payload.CouponCode,
		Lines:              reqLines,
		ShippingAddress:    payload.ShippingAddress,
		Note:               payload.Note,
		ExpectedFinalPrice: quote.FinalPrice,
		MaxFinalPrice:      quote.Budget,
	})
}

func (s *proposalService) executeRefundPaidOrderInTx(
	ctx context.Context,
	txDB dbs.Database,
	proposal *model.AgentActionProposal,
	idempotencyKey string,
) (*orderModel.Order, *paymentModel.PaymentRefund, error) {
	var payload model.RefundPaidOrderPayload
	if err := json.Unmarshal(proposal.PayloadJSON, &payload); err != nil {
		return nil, nil, fmt.Errorf("decode refund_paid_order payload: %w", err)
	}
	order, err := s.orderSvc.ExecutePaidCancelInTx(ctx, txDB, *proposal.OrderID, proposal.ExpectedOrderUpdatedAt)
	if err != nil {
		return nil, nil, err
	}
	refund, err := s.txPaymentRepoFn(txDB).MarkRefundPendingInTx(
		ctx,
		*proposal.OrderID,
		proposal.ID,
		idempotencyKey,
		payload.Reason,
	)
	if err != nil {
		return nil, nil, err
	}
	return order, refund, nil
}

func (s *proposalService) executeIssueCompCouponInTx(
	ctx context.Context,
	txDB dbs.Database,
	proposal *model.AgentActionProposal,
	now time.Time,
) (*orderModel.Coupon, error) {
	var payload model.IssueCompCouponPayload
	if err := json.Unmarshal(proposal.PayloadJSON, &payload); err != nil {
		return nil, fmt.Errorf("decode issue_compensation_coupon payload: %w", err)
	}
	targetUserID := strings.TrimSpace(payload.TargetUserID)
	if targetUserID == "" {
		targetUserID = proposal.ActorUserID
	}
	proposalID := proposal.ID
	expiresAt := now.Add(compensationCouponTTLDays * 24 * time.Hour)
	coupon := &orderModel.Coupon{
		DiscountType:     orderModel.DiscountType(payload.DiscountType),
		DiscountValue:    payload.DiscountValue,
		MinOrderAmount:   payload.MinOrderAmount,
		MaxUsage:         1,
		ExpiresAt:        &expiresAt,
		AssignedUserID:   &targetUserID,
		SourceProposalID: &proposalID,
	}
	if err := s.txCouponRepoFn(txDB).IssueCompensationCouponInTx(ctx, coupon); err != nil {
		return nil, err
	}
	return coupon, nil
}

func (s *proposalService) handleInsufficientStockConflict(
	ctx context.Context,
	proposalID, idempotencyKey string,
	stockErr *orderSvc.InsufficientStockError,
) error {
	var original *model.AgentActionProposal
	var outcome error
	err := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		p, err := s.proposalRepo.GetByIDForUpdate(ctx, txDB, proposalID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.Wrap(apperror.ErrNotFound, err)
			}
			return err
		}
		if replayed := replayProposalConflict(p, idempotencyKey); replayed != nil {
			outcome = replayed
			return nil
		}
		if p.Status != model.ProposalStatusPending {
			return ErrProposalConflict
		}
		conflict, err := s.buildInsufficientStockConflict(ctx, txDB, p, stockErr)
		if err != nil {
			return err
		}
		if err := s.saveProposalConflict(ctx, txDB, p, idempotencyKey, storedProposalConflict{Stock: conflict}, conflict.Message); err != nil {
			return err
		}
		original = p
		outcome = conflict
		return nil
	})
	if err != nil {
		return err
	}
	if stock, ok := outcome.(*InsufficientStockConflictError); ok && stock.ReplanProposal == nil && original != nil {
		s.bestEffortSyncSessionAfterConfirm(original, nil)
	}
	return outcome
}

func (s *proposalService) buildInsufficientStockConflict(
	ctx context.Context,
	txDB dbs.Database,
	original *model.AgentActionProposal,
	stockErr *orderSvc.InsufficientStockError,
) (*InsufficientStockConflictError, error) {
	conflictPID := ""
	conflictQty := 0
	if stockErr != nil {
		conflictPID = stockErr.ProductID
		conflictQty = stockErr.Requested
	}

	outErr := &InsufficientStockConflictError{
		ProductID: conflictPID,
		Requested: conflictQty,
		Message:   fmt.Sprintf("商品 %s 库存不足（需要 %d 件）", conflictPID, conflictQty),
	}

	var payload model.PlaceOrderPayload
	if err := json.Unmarshal(original.PayloadJSON, &payload); err != nil {
		outErr.ReplanError = fmt.Sprintf("decode original payload: %v", err)
		return outErr, nil
	}

	var dryRun tools.PlaceOrderDryRun
	if len(original.DryRunResultJSON) > 0 {
		if err := json.Unmarshal(original.DryRunResultJSON, &dryRun); err != nil {
			outErr.ReplanError = fmt.Sprintf("decode original dry-run constraints: %v", err)
			return outErr, nil
		}
	}

	if conflictPID == "" && s.catalog != nil {
		for _, l := range payload.Lines {
			if prod, err := s.catalog.GetProductByID(ctx, l.ProductID); err == nil {
				if !prod.Active || prod.AvailableStock() < l.Quantity {
					conflictPID = l.ProductID
					conflictQty = l.Quantity
					break
				}
			}
		}
	}
	outErr.ProductID = conflictPID
	outErr.Requested = conflictQty
	outErr.Message = fmt.Sprintf("商品 %s 库存不足（需要 %d 件）", conflictPID, conflictQty)

	if s.replanner == nil || conflictPID == "" || len(payload.Lines) == 0 {
		outErr.ReplanError = solver.ErrNoSubstituteWithinConstraints.Error()
		return outErr, nil
	}

	origLines := make([]solver.OrderLineInput, 0, len(payload.Lines))
	for _, l := range payload.Lines {
		origLines = append(origLines, solver.OrderLineInput{
			ProductID: l.ProductID,
			Quantity:  l.Quantity,
			UnitPrice: l.UnitPrice,
		})
	}

	budget := dryRun.Budget
	if budget <= 0 {
		budget = dryRun.FinalPrice
	}
	if budget <= 0 {
		budget = dryRun.TotalPrice
	}

	sol, replanErr := s.replanner.ReplanAfterInsufficientStock(ctx, solver.ReplanInput{
		UserID:            original.ActorUserID,
		OriginalLines:     origLines,
		ConflictProductID: conflictPID,
		ConflictRequested: conflictQty,
		Budget:            budget,
		MinRating:         dryRun.MinRating,
		AvoidKeywords:     dryRun.AvoidKeywords,
	})
	if replanErr != nil {
		if !errors.Is(replanErr, solver.ErrNoSubstituteWithinConstraints) {
			return nil, replanErr
		}
		outErr.ReplanError = replanErr.Error()
		outErr.Message = fmt.Sprintf("商品 %s 库存不足，且约束内暂无合法平替：%s", conflictPID, replanErr.Error())
		return outErr, nil
	}

	newLines := make([]model.PlaceOrderLinePayload, 0, len(sol.Lines))
	for _, l := range sol.Lines {
		newLines = append(newLines, model.PlaceOrderLinePayload{
			ProductID:   l.ProductID,
			Quantity:    l.Quantity,
			UnitPrice:   l.UnitPrice,
			ProductName: l.Name,
		})
	}
	newPayloadBytes, err := json.Marshal(model.PlaceOrderPayload{
		Lines:           newLines,
		CouponCode:      sol.CouponCode,
		ShippingAddress: payload.ShippingAddress,
		Note:            payload.Note,
	})
	if err != nil {
		return nil, err
	}

	newDryRunBytes, err := json.Marshal(map[string]any{
		"lines":                       newLines,
		"coupon_code":                 sol.CouponCode,
		"total_price":                 sol.TotalPrice,
		"discount_amount":             sol.DiscountAmount,
		"final_price":                 sol.FinalPrice,
		"free_shipping":               sol.FreeShipping,
		"budget":                      budget,
		"min_rating":                  dryRun.MinRating,
		"avoid_keywords":              dryRun.AvoidKeywords,
		"substituted_from_product_id": sol.SubstitutedFromProductID,
		"substituted_to_product_id":   sol.SubstitutedToProductID,
		"savings_reason":              sol.SavingsReason,
	})
	if err != nil {
		return nil, err
	}

	replanProposal := &model.AgentActionProposal{
		SessionID:           original.SessionID,
		TraceID:             original.TraceID,
		ActorUserID:         original.ActorUserID,
		RequiredRole:        model.RequiredRoleCustomer,
		ActionType:          model.ActionTypePlaceOrder,
		ExpectedOrderStatus: "",
		PayloadJSON:         newPayloadBytes,
		DryRunResultJSON:    newDryRunBytes,
		Status:              model.ProposalStatusPending,
		ExpiresAt:           time.Now().UTC().Add(time.Duration(s.cfg.AgentProposalTTLMinutes) * time.Minute),
	}
	if err := s.proposalRepo.CreateInTx(ctx, txDB, replanProposal); err != nil {
		return nil, err
	}

	outErr.ReplanProposal = replanProposal
	outErr.ReplanSolution = sol
	outErr.Message = fmt.Sprintf("商品 %s 库存不足，已自动生成同约束平替方案：%s", conflictPID, sol.SavingsReason)
	return outErr, nil
}

func (s *proposalService) RejectProposal(
	ctx context.Context,
	proposalID, actorID, actorRole, reason string,
) (*model.AgentActionProposal, error) {
	proposalID = strings.TrimSpace(proposalID)
	actorID = strings.TrimSpace(actorID)
	actorRole = strings.TrimSpace(actorRole)
	reason = strings.TrimSpace(reason)

	if proposalID == "" {
		return nil, apperror.WrapMessage(apperror.ErrBadRequest, nil, "proposal_id is required")
	}
	if actorID == "" {
		return nil, apperror.ErrUnauthorized
	}

	var updated *model.AgentActionProposal
	txErr := s.db.RunInTx(ctx, func(txDB dbs.Database) error {
		locked, err := s.proposalRepo.GetByIDForUpdate(ctx, txDB, proposalID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.Wrap(apperror.ErrNotFound, err)
			}
			return err
		}

		switch locked.RequiredRole {
		case model.RequiredRoleAdmin:
			if actorRole != model.RequiredRoleAdmin {
				return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "admin role required to reject this proposal")
			}
		case model.RequiredRoleCustomer:
			if actorID != locked.ActorUserID {
				return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "cannot reject another user's proposal")
			}
		default:
			return apperror.WrapMessage(apperror.ErrForbidden, apperror.ErrForbidden, "unsupported required_role")
		}

		if locked.Status != model.ProposalStatusPending {
			return apperror.WrapMessage(
				ErrProposalConflict,
				ErrProposalConflict,
				fmt.Sprintf("proposal status is %s, expected pending_approval", locked.Status),
			)
		}

		now := time.Now().UTC()
		locked.Status = model.ProposalStatusRejected
		locked.ConfirmedBy = &actorID
		locked.ConfirmedAt = &now
		if reason != "" {
			locked.RejectedReason = &reason
		}
		if err := s.proposalRepo.UpdateInTx(ctx, txDB, locked); err != nil {
			return err
		}
		updated = locked
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}

	s.bestEffortSetSessionActive(updated.SessionID)
	return updated, nil
}

func (s *proposalService) ListAdminProposals(ctx context.Context, status string, limit, offset int) ([]*model.AgentActionProposal, int64, error) {
	return s.proposalRepo.ListAdminQueue(ctx, strings.TrimSpace(status), limit, offset)
}

func (s *proposalService) ListTraces(ctx context.Context, limit, offset int) ([]*model.AgentTrace, int64, error) {
	return s.traceRepo.ListTraces(ctx, limit, offset)
}

func (s *proposalService) GetTraceWithSpans(ctx context.Context, traceID string) (*model.AgentTrace, []*model.AgentSpan, error) {
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return nil, nil, apperror.WrapMessage(apperror.ErrBadRequest, nil, "trace_id is required")
	}
	trace, spans, err := s.traceRepo.GetTraceWithSpans(ctx, traceID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, apperror.Wrap(apperror.ErrNotFound, err)
		}
		return nil, nil, err
	}
	return trace, spans, nil
}

func (s *proposalService) bestEffortSyncSessionAfterConfirm(proposal *model.AgentActionProposal, res *ConfirmProposalResult) {
	if s.sessionRepo == nil || proposal == nil {
		return
	}
	bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	proposals, err := s.proposalRepo.ListBySession(bgCtx, proposal.SessionID)
	if err != nil {
		logger.Warnf("agent confirm: read session %s proposals failed: %v", proposal.SessionID, err)
		return
	}
	status := model.SessionStatusActive
	newerOrder := false
	now := time.Now().UTC()
	for _, p := range proposals {
		if p.Status == model.ProposalStatusPending && p.ExpiresAt.After(now) {
			status = model.SessionStatusWaitingApproval
		}
		if p.Status == model.ProposalStatusExecuted && p.ActionType == model.ActionTypePlaceOrder &&
			p.ConfirmedAt != nil && proposal.ConfirmedAt != nil && p.ConfirmedAt.After(*proposal.ConfirmedAt) {
			newerOrder = true
		}
	}
	session, err := s.sessionRepo.GetByID(bgCtx, proposal.SessionID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return
	}
	if err != nil {
		logger.Warnf("agent confirm: read session %s failed: %v", proposal.SessionID, err)
		return
	}
	if session.Status != status {
		if err := s.sessionRepo.UpdateStatus(bgCtx, proposal.SessionID, status); err != nil {
			logger.Warnf("agent confirm: update session %s status failed: %v", proposal.SessionID, err)
		}
	}
	if res != nil && res.Order != nil && proposal.ActionType == model.ActionTypePlaceOrder && !newerOrder &&
		(session.ActiveOrderID == nil || *session.ActiveOrderID != res.Order.ID) {
		oid := res.Order.ID
		if err := s.sessionRepo.UpdateActiveOrder(bgCtx, proposal.SessionID, &oid); err != nil {
			logger.Warnf("agent confirm: update session %s active_order_id failed: %v", proposal.SessionID, err)
		}
	}
}

func (s *proposalService) saveProposalConflict(ctx context.Context, txDB dbs.Database, p *model.AgentActionProposal, key string, conflict storedProposalConflict, message string) error {
	result, err := json.Marshal(conflict)
	if err != nil {
		return err
	}
	p.Status = model.ProposalStatusConflicted
	p.ErrorMessage = &message
	p.ConfirmIdempotencyKey = &key
	p.ResultJSON = result
	err = s.proposalRepo.UpdateInTx(ctx, txDB, p)
	if isUniqueConstraintErr(err, "idx_agent_proposals_idempotency_key") {
		return apperror.WrapMessage(ErrProposalConflict, err, "idempotency_key already used by another proposal")
	}
	return err
}

func replayProposalConflict(p *model.AgentActionProposal, key string) error {
	if p.Status != model.ProposalStatusConflicted || p.ConfirmIdempotencyKey == nil || *p.ConfirmIdempotencyKey != key {
		return nil
	}
	var conflict storedProposalConflict
	if err := json.Unmarshal(p.ResultJSON, &conflict); err != nil {
		return nil
	}
	if conflict.Stock != nil {
		return conflict.Stock
	}
	if conflict.QuoteMessage != "" {
		return apperror.WrapMessage(orderSvc.ErrQuoteChanged, orderSvc.ErrQuoteChanged, conflict.QuoteMessage)
	}
	return nil
}

func (s *proposalService) bestEffortSetSessionActive(sessionID string) {
	if s.sessionRepo == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	bgCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.sessionRepo.UpdateStatus(bgCtx, sessionID, model.SessionStatusActive); err != nil {
		logger.Warnf("agent: update session %s status failed: %v", sessionID, err)
	}
}

func decodeReplayResult(p *model.AgentActionProposal) *ConfirmProposalResult {
	res := &ConfirmProposalResult{
		Proposal: p,
		Replayed: true,
	}
	if len(p.ResultJSON) > 0 {
		var stored storedConfirmResult
		if err := json.Unmarshal(p.ResultJSON, &stored); err == nil {
			res.Order = stored.Order
			res.PaymentRefund = stored.PaymentRefund
			res.Coupon = stored.Coupon
		}
	}
	return res
}

func isOrderDrifted(order *orderModel.Order, proposal *model.AgentActionProposal) bool {
	if string(order.Status) != proposal.ExpectedOrderStatus {
		return true
	}
	if proposal.ExpectedOrderUpdatedAt != nil {
		actualTS := order.UpdatedAt.UTC().Truncate(time.Microsecond)
		expectedTS := proposal.ExpectedOrderUpdatedAt.UTC().Truncate(time.Microsecond)
		if !actualTS.Equal(expectedTS) {
			return true
		}
	}
	return false
}

func isUniqueConstraintErr(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return constraint == "" || pgErr.ConstraintName == constraint
	}
	return false
}
