package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Session scenes.
const (
	SessionScenePrePurchase  = "pre_purchase"
	SessionScenePostPurchase = "post_purchase"
	SessionSceneGeneral      = "general"
)

// Session statuses.
const (
	SessionStatusActive          = "active"
	SessionStatusWaitingApproval = "waiting_approval"
	SessionStatusCompleted       = "completed"
)

// Message roles.
const (
	MessageRoleSystem    = "system"
	MessageRoleUser      = "user"
	MessageRoleAssistant = "assistant"
	MessageRoleTool      = "tool"
)

// Trace final statuses.
const (
	TraceStatusAnswered        = "answered"
	TraceStatusPendingApproval = "pending_approval"
	TraceStatusBlocked         = "blocked"
	TraceStatusError           = "error"
	TraceStatusMaxSteps        = "max_steps"
)

// Span types and statuses.
const (
	SpanTypeLLM    = "llm"
	SpanTypeTool   = "tool"
	SpanTypeRAG    = "rag"
	SpanTypeSolver = "solver"
	SpanTypeGuard  = "guard"
	SpanTypeHITL   = "hitl"

	SpanStatusOK          = "ok"
	SpanStatusSchemaRetry = "schema_retry"
	SpanStatusLoopBroken  = "loop_broken"
	SpanStatusError       = "error"
	SpanStatusFallback    = "fallback"
)

// Proposal statuses.
const (
	ProposalStatusPending    = "pending_approval"
	ProposalStatusExecuted   = "executed"
	ProposalStatusRejected   = "rejected"
	ProposalStatusExpired    = "expired"
	ProposalStatusConflicted = "conflicted"
)

// Proposal action types.
const (
	ActionTypePlaceOrder      = "place_order"
	ActionTypeRefundPaidOrder = "refund_paid_order"
	ActionTypeIssueCompCoupon = "issue_compensation_coupon"
)

// Proposal required roles.
const (
	RequiredRoleCustomer = "customer"
	RequiredRoleAdmin    = "admin"
)

// AgentSession maps to the agent_sessions table in 0002_agent_option_a.up.sql.
type AgentSession struct {
	ID            string    `json:"id" gorm:"column:id;type:text;primaryKey"`
	CreatedAt     time.Time `json:"created_at" gorm:"column:created_at;not null;autoCreateTime"`
	UpdatedAt     time.Time `json:"updated_at" gorm:"column:updated_at;not null;autoUpdateTime"`
	UserID        string    `json:"user_id" gorm:"column:user_id;type:text;not null"`
	Role          string    `json:"role" gorm:"column:role;type:text;not null"`
	Scene         string    `json:"scene" gorm:"column:scene;type:text;not null;default:'general'"`
	Status        string    `json:"status" gorm:"column:status;type:text;not null;default:'active'"`
	ActiveOrderID *string   `json:"active_order_id,omitempty" gorm:"column:active_order_id;type:text"`
}

func (AgentSession) TableName() string {
	return "agent_sessions"
}

func (s *AgentSession) BeforeCreate(_ *gorm.DB) error {
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if s.Scene == "" {
		s.Scene = SessionSceneGeneral
	}
	if s.Status == "" {
		s.Status = SessionStatusActive
	}
	return nil
}

// AgentMessage maps to the agent_messages table in 0002_agent_option_a.up.sql.
type AgentMessage struct {
	ID            string          `json:"id" gorm:"column:id;type:text;primaryKey"`
	CreatedAt     time.Time       `json:"created_at" gorm:"column:created_at;not null;autoCreateTime"`
	SessionID     string          `json:"session_id" gorm:"column:session_id;type:text;not null"`
	Seq           int             `json:"seq" gorm:"column:seq;not null"`
	Role          string          `json:"role" gorm:"column:role;type:text;not null"`
	Content       string          `json:"content" gorm:"column:content;type:text;not null"`
	ToolCallsJSON json.RawMessage `json:"tool_calls_json,omitempty" gorm:"column:tool_calls_json;type:jsonb"`
	ToolCallID    *string         `json:"tool_call_id,omitempty" gorm:"column:tool_call_id;type:text"`
	ProposalID    *string         `json:"proposal_id,omitempty" gorm:"column:proposal_id;type:text"`
}

func (AgentMessage) TableName() string {
	return "agent_messages"
}

func (m *AgentMessage) BeforeCreate(_ *gorm.DB) error {
	if m.ID == "" {
		m.ID = uuid.NewString()
	}
	if len(m.ToolCallsJSON) == 0 {
		m.ToolCallsJSON = nil
	}
	return nil
}

// AgentTrace maps to the agent_traces table in 0002_agent_option_a.up.sql.
type AgentTrace struct {
	ID               string    `json:"id" gorm:"column:id;type:text;primaryKey"`
	CreatedAt        time.Time `json:"created_at" gorm:"column:created_at;not null;autoCreateTime"`
	SessionID        string    `json:"session_id" gorm:"column:session_id;type:text;not null"`
	UserID           string    `json:"user_id" gorm:"column:user_id;type:text;not null"`
	RequestText      string    `json:"request_text" gorm:"column:request_text;type:text;not null"`
	FinalStatus      string    `json:"final_status" gorm:"column:final_status;type:text;not null"`
	TotalSteps       int       `json:"total_steps" gorm:"column:total_steps;not null;default:0"`
	PromptTokens     int       `json:"prompt_tokens" gorm:"column:prompt_tokens;not null;default:0"`
	CompletionTokens int       `json:"completion_tokens" gorm:"column:completion_tokens;not null;default:0"`
	LatencyMS        int64     `json:"latency_ms" gorm:"column:latency_ms;not null;default:0"`
	ModelUsed        string    `json:"model_used" gorm:"column:model_used;type:text;not null;default:''"`
	ErrorMessage     *string   `json:"error_message,omitempty" gorm:"column:error_message;type:text"`
}

func (AgentTrace) TableName() string {
	return "agent_traces"
}

func (t *AgentTrace) BeforeCreate(_ *gorm.DB) error {
	if t.ID == "" {
		t.ID = uuid.NewString()
	}
	return nil
}

// AgentSpan maps to the agent_spans table in 0002_agent_option_a.up.sql.
type AgentSpan struct {
	ID         string          `json:"id" gorm:"column:id;type:text;primaryKey"`
	CreatedAt  time.Time       `json:"created_at" gorm:"column:created_at;not null;autoCreateTime"`
	TraceID    string          `json:"trace_id" gorm:"column:trace_id;type:text;not null"`
	StepNo     int             `json:"step_no" gorm:"column:step_no;not null"`
	SpanType   string          `json:"span_type" gorm:"column:span_type;type:text;not null"`
	Name       string          `json:"name" gorm:"column:name;type:text;not null"`
	ArgsHash   *string         `json:"args_hash,omitempty" gorm:"column:args_hash;type:text"`
	Status     string          `json:"status" gorm:"column:status;type:text;not null"`
	LatencyMS  int64           `json:"latency_ms" gorm:"column:latency_ms;not null;default:0"`
	TokensIn   int             `json:"tokens_in" gorm:"column:tokens_in;not null;default:0"`
	TokensOut  int             `json:"tokens_out" gorm:"column:tokens_out;not null;default:0"`
	DetailJSON json.RawMessage `json:"detail_json" gorm:"column:detail_json;type:jsonb;not null;default:'{}'"`
}

func (AgentSpan) TableName() string {
	return "agent_spans"
}

func (s *AgentSpan) BeforeCreate(_ *gorm.DB) error {
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if len(s.DetailJSON) == 0 {
		s.DetailJSON = json.RawMessage(`{}`)
	}
	return nil
}

// AgentActionProposal maps to the agent_action_proposals table in 0002_agent_option_a.up.sql.
type AgentActionProposal struct {
	ID                     string          `json:"id" gorm:"column:id;type:text;primaryKey"`
	CreatedAt              time.Time       `json:"created_at" gorm:"column:created_at;not null;autoCreateTime"`
	UpdatedAt              time.Time       `json:"updated_at" gorm:"column:updated_at;not null;autoUpdateTime"`
	SessionID              string          `json:"session_id" gorm:"column:session_id;type:text;not null"`
	TraceID                *string         `json:"trace_id,omitempty" gorm:"column:trace_id;type:text"`
	ActorUserID            string          `json:"actor_user_id" gorm:"column:actor_user_id;type:text;not null"`
	RequiredRole           string          `json:"required_role" gorm:"column:required_role;type:text;not null"`
	ActionType             string          `json:"action_type" gorm:"column:action_type;type:text;not null"`
	OrderID                *string         `json:"order_id,omitempty" gorm:"column:order_id;type:text"`
	ExpectedOrderStatus    string          `json:"expected_order_status" gorm:"column:expected_order_status;type:text;not null;default:''"`
	ExpectedOrderUpdatedAt *time.Time      `json:"expected_order_updated_at,omitempty" gorm:"column:expected_order_updated_at"`
	PayloadJSON            json.RawMessage `json:"payload_json" gorm:"column:payload_json;type:jsonb;not null"`
	DryRunResultJSON       json.RawMessage `json:"dry_run_result_json" gorm:"column:dry_run_result_json;type:jsonb;not null;default:'{}'"`
	Status                 string          `json:"status" gorm:"column:status;type:text;not null;default:'pending_approval'"`
	ExpiresAt              time.Time       `json:"expires_at" gorm:"column:expires_at;not null"`
	ConfirmIdempotencyKey  *string         `json:"confirm_idempotency_key,omitempty" gorm:"column:confirm_idempotency_key;type:text"`
	ConfirmedBy            *string         `json:"confirmed_by,omitempty" gorm:"column:confirmed_by;type:text"`
	ConfirmedAt            *time.Time      `json:"confirmed_at,omitempty" gorm:"column:confirmed_at"`
	RejectedReason         *string         `json:"rejected_reason,omitempty" gorm:"column:rejected_reason;type:text"`
	ResultJSON             json.RawMessage `json:"result_json,omitempty" gorm:"column:result_json;type:jsonb"`
	ErrorMessage           *string         `json:"error_message,omitempty" gorm:"column:error_message;type:text"`
}

func (AgentActionProposal) TableName() string {
	return "agent_action_proposals"
}

func (p *AgentActionProposal) BeforeCreate(_ *gorm.DB) error {
	if p.ID == "" {
		p.ID = uuid.NewString()
	}
	if p.Status == "" {
		p.Status = ProposalStatusPending
	}
	p.normalizeJSONFields()
	return nil
}

func (p *AgentActionProposal) BeforeSave(_ *gorm.DB) error {
	p.normalizeJSONFields()
	return nil
}

func (p *AgentActionProposal) normalizeJSONFields() {
	if len(p.PayloadJSON) == 0 {
		p.PayloadJSON = json.RawMessage(`{}`)
	}
	if len(p.DryRunResultJSON) == 0 {
		p.DryRunResultJSON = json.RawMessage(`{}`)
	}
	if len(p.ResultJSON) == 0 {
		p.ResultJSON = nil
	}
}
