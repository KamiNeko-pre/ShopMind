package http

// CreateSessionReq is the optional JSON body for POST /api/v1/agent/sessions.
type CreateSessionReq struct {
	Scene         string `json:"scene,omitempty"`
	ActiveOrderID string `json:"active_order_id,omitempty"`
}

// StreamChatReq is the JSON body for POST /api/v1/agent/chat/stream.
type StreamChatReq struct {
	SessionID   string   `json:"session_id"`
	Message     string   `json:"message"`
	Model       string   `json:"model,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	MaxTokens   int      `json:"max_tokens,omitempty"`
}

// ConfirmProposalReq is the optional JSON body for POST /api/v1/agent/proposals/:id/confirm
// when the caller does not pass the Idempotency-Key HTTP header.
type ConfirmProposalReq struct {
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// RejectProposalReq is the optional JSON body for POST /api/v1/agent/proposals/:id/reject.
type RejectProposalReq struct {
	Reason string `json:"reason,omitempty"`
}

// ListAdminProposalsReq binds query parameters for GET /api/v1/admin/agent/proposals.
type ListAdminProposalsReq struct {
	Status string `form:"status"`
	Limit  int    `form:"limit"`
	Offset int    `form:"offset"`
	Page   int    `form:"page"`
}

// ListTracesReq binds query parameters for GET /api/v1/admin/agent/traces.
type ListTracesReq struct {
	Limit  int `form:"limit"`
	Offset int `form:"offset"`
	Page   int `form:"page"`
}
