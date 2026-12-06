package loop

import (
	"goshop/pkg/llm"
)

// FinalStatus matches migrations/0002_agent_option_a.up.sql agent_traces.final_status.
type FinalStatus string

const (
	StatusAnswered        FinalStatus = "answered"
	StatusPendingApproval FinalStatus = "pending_approval"
	StatusBlocked         FinalStatus = "blocked"
	StatusError           FinalStatus = "error"
	StatusMaxSteps        FinalStatus = "max_steps"
)

// SpanType values match migrations/0002_agent_option_a.up.sql agent_spans.span_type.
const (
	SpanTypeLLM    = "llm"
	SpanTypeTool   = "tool"
	SpanTypeRAG    = "rag"
	SpanTypeSolver = "solver"
	SpanTypeGuard  = "guard"
	SpanTypeHITL   = "hitl"
)

// SpanStatus values match migrations/0002_agent_option_a.up.sql agent_spans.status.
const (
	SpanStatusOK          = "ok"
	SpanStatusSchemaRetry = "schema_retry"
	SpanStatusLoopBroken  = "loop_broken"
	SpanStatusError       = "error"
	SpanStatusFallback    = "fallback"
)

// EventType values match the SSE event stream contract.
type EventType string

const (
	EventMeta       EventType = "meta"
	EventDelta      EventType = "delta"
	EventToolCall   EventType = "tool_call"
	EventToolResult EventType = "tool_result"
	EventProposal   EventType = "proposal"
	EventReplan     EventType = "replan"
	EventDone       EventType = "done"
	EventError      EventType = "error"
)

// Event is emitted via RunRequest.OnEvent during a bounded loop run.
type Event struct {
	Type        EventType      `json:"type"`
	StepNo      int            `json:"step_no,omitempty"`
	Delta       string         `json:"delta,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	ToolName    string         `json:"tool_name,omitempty"`
	ArgsHash    string         `json:"args_hash,omitempty"`
	Content     string         `json:"content,omitempty"`
	ProposalID  string         `json:"proposal_id,omitempty"`
	Proposal    any            `json:"proposal,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	Untrusted   bool           `json:"untrusted,omitempty"`
	FinalStatus FinalStatus    `json:"final_status,omitempty"`
	Error       string         `json:"error,omitempty"`
}

// RunRequest configures one bounded agent loop execution for a user turn.
type RunRequest struct {
	SessionID     string
	TraceID       string
	ActorUserID   string
	ActorRole     string
	ActiveOrderID string
	Messages      []llm.Message
	Model         string
	Temperature   *float64
	MaxTokens     int
	OnEvent       func(Event)
}

// SpanRecord captures one step-level LLM, tool, guard, or HITL span for trace persistence.
type SpanRecord struct {
	StepNo    int            `json:"step_no"`
	SpanType  string         `json:"span_type"`
	Name      string         `json:"name"`
	ArgsHash  string         `json:"args_hash,omitempty"`
	Status    string         `json:"status"`
	LatencyMS int64          `json:"latency_ms"`
	TokensIn  int            `json:"tokens_in"`
	TokensOut int            `json:"tokens_out"`
	Detail    map[string]any `json:"detail,omitempty"`
}

// RunResult holds the terminal status, answer or pending proposal, trace metrics,
// newly produced messages, and collected spans for one Run invocation.
type RunResult struct {
	FinalStatus      FinalStatus   `json:"final_status"`
	Answer           string        `json:"answer"`
	ProposalID       string        `json:"proposal_id,omitempty"`
	Proposal         any           `json:"proposal,omitempty"`
	TotalSteps       int           `json:"total_steps"`
	PromptTokens     int           `json:"prompt_tokens"`
	CompletionTokens int           `json:"completion_tokens"`
	LatencyMS        int64         `json:"latency_ms"`
	GuardOverheadMS  float64       `json:"guard_overhead_ms,omitempty"`
	ModelUsed        string        `json:"model_used"`
	ErrorMessage     string        `json:"error_message,omitempty"`
	NewMessages      []llm.Message `json:"new_messages"`
	Spans            []SpanRecord  `json:"spans"`
}
