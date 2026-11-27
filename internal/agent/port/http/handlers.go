package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"

	"goshop/internal/agent/loop"
	"goshop/internal/agent/service"
	"goshop/pkg/apperror"
	"goshop/pkg/response"
)

// Handler serves customer and admin HTTP/SSE endpoints for the agent subsystem.
type Handler struct {
	chatSvc     service.ChatService
	proposalSvc service.ProposalService
}

// NewHandler constructs an agent HTTP/SSE Handler.
func NewHandler(chatSvc service.ChatService, proposalSvc service.ProposalService) *Handler {
	return &Handler{
		chatSvc:     chatSvc,
		proposalSvc: proposalSvc,
	}
}

// CreateSession handles POST /api/v1/agent/sessions.
func (h *Handler) CreateSession(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}
	role := c.GetString("role")

	var req CreateSessionReq
	if err := bindOptionalJSON(c, &req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	session, err := h.chatSvc.CreateSession(c.Request.Context(), service.CreateSessionRequest{
		UserID:        userID,
		Role:          role,
		Scene:         req.Scene,
		ActiveOrderID: req.ActiveOrderID,
	})
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, session)
}

// GetSession handles GET /api/v1/agent/sessions/:id.
func (h *Handler) GetSession(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}
	role := c.GetString("role")
	sessionID := c.Param("id")

	detail, err := h.chatSvc.GetSession(c.Request.Context(), sessionID, userID, role)
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, detail)
}

// StreamChat handles POST /api/v1/agent/chat/stream over SSE (text/event-stream).
func (h *Handler) StreamChat(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}
	role := c.GetString("role")

	var req StreamChatReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.Message) == "" {
		apperror.WrapMessage(apperror.ErrBadRequest, nil, "session_id and message are required").HTTPError(c)
		return
	}

	flusher, _ := c.Writer.(http.Flusher)
	var (
		mu             sync.Mutex
		headersSent    bool
		errorEventSent bool
	)

	writeSSE := func(ev loop.Event) {
		mu.Lock()
		defer mu.Unlock()

		if c.Request.Context().Err() != nil {
			return
		}
		if ev.Type == loop.EventError {
			errorEventSent = true
		}
		if !headersSent {
			c.Header("Content-Type", "text/event-stream; charset=utf-8")
			c.Header("Cache-Control", "no-cache")
			c.Header("Connection", "keep-alive")
			c.Header("X-Accel-Buffering", "no")
			c.Status(http.StatusOK)
			headersSent = true
		}

		payload, err := json.Marshal(ev)
		if err != nil {
			return
		}
		eventName := string(ev.Type)
		if eventName == "" {
			eventName = "message"
		}
		_, _ = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventName, payload)
		if flusher != nil {
			flusher.Flush()
		}
	}

	_, err := h.chatSvc.StreamChat(c.Request.Context(), service.StreamChatRequest{
		SessionID:   req.SessionID,
		ActorID:     userID,
		ActorRole:   role,
		Message:     req.Message,
		Model:       req.Model,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}, writeSSE)

	if err != nil {
		mu.Lock()
		sent := headersSent
		errSent := errorEventSent
		mu.Unlock()
		if !sent {
			apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
			return
		}
		if !errSent && c.Request.Context().Err() == nil {
			writeSSE(loop.Event{
				Type:        loop.EventError,
				FinalStatus: loop.StatusError,
				Error:       err.Error(),
			})
		}
	}
}

// ConfirmProposal handles POST /api/v1/agent/proposals/:id/confirm.
func (h *Handler) ConfirmProposal(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}
	role := c.GetString("role")
	proposalID := c.Param("id")

	var req ConfirmProposalReq
	if err := bindOptionalJSON(c, &req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	idempotencyKey := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if idempotencyKey == "" {
		idempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	}

	res, err := h.proposalSvc.ConfirmProposal(c.Request.Context(), proposalID, userID, role, idempotencyKey)
	if err != nil {
		var stockConflict *service.InsufficientStockConflictError
		if errors.As(err, &stockConflict) {
			c.JSON(http.StatusConflict, gin.H{
				"result": gin.H{
					"replan_proposal": stockConflict.ReplanProposal,
					"replan_solution": stockConflict.ReplanSolution,
					"replan_error":    stockConflict.ReplanError,
				},
				"replan_proposal": stockConflict.ReplanProposal,
				"error": gin.H{
					"code":    "INSUFFICIENT_STOCK",
					"message": stockConflict.Error(),
					"details": gin.H{
						"product_id":   stockConflict.ProductID,
						"requested":    stockConflict.Requested,
						"replan_error": stockConflict.ReplanError,
					},
				},
			})
			return
		}
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, res)
}

// RejectProposal handles POST /api/v1/agent/proposals/:id/reject.
func (h *Handler) RejectProposal(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}
	role := c.GetString("role")
	proposalID := c.Param("id")

	var req RejectProposalReq
	if err := bindOptionalJSON(c, &req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	proposal, err := h.proposalSvc.RejectProposal(c.Request.Context(), proposalID, userID, role, req.Reason)
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, proposal)
}

// ListAdminProposals handles GET /api/v1/admin/agent/proposals.
func (h *Handler) ListAdminProposals(c *gin.Context) {
	var req ListAdminProposalsReq
	if err := c.ShouldBindQuery(&req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	limit, offset := resolvePagination(req.Limit, req.Offset, req.Page)
	proposals, total, err := h.proposalSvc.ListAdminProposals(c.Request.Context(), req.Status, limit, offset)
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, gin.H{
		"proposals": proposals,
		"total":     total,
		"limit":     limit,
		"offset":    offset,
	})
}

// ListTraces handles GET /api/v1/admin/agent/traces.
func (h *Handler) ListTraces(c *gin.Context) {
	var req ListTracesReq
	if err := c.ShouldBindQuery(&req); err != nil {
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	limit, offset := resolvePagination(req.Limit, req.Offset, req.Page)
	traces, total, err := h.proposalSvc.ListTraces(c.Request.Context(), limit, offset)
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, gin.H{
		"traces": traces,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

// GetTraceDetail handles GET /api/v1/admin/agent/traces/:id.
func (h *Handler) GetTraceDetail(c *gin.Context) {
	traceID := c.Param("id")
	trace, spans, err := h.proposalSvc.GetTraceWithSpans(c.Request.Context(), traceID)
	if err != nil {
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, gin.H{
		"trace": trace,
		"spans": spans,
	})
}

func bindOptionalJSON(c *gin.Context, target any) error {
	if c.Request == nil || c.Request.Body == nil || c.Request.ContentLength == 0 {
		return nil
	}
	err := c.ShouldBindJSON(target)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func resolvePagination(limit, offset, page int) (int, int) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	if offset == 0 && page > 1 {
		offset = (page - 1) * limit
	}
	return limit, offset
}
