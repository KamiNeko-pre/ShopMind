package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"goshop/pkg/llm"
)

const (
	RoleCustomer = "customer"
	RoleAdmin    = "admin"
)

var (
	// ErrToolNotFound indicates no tool with the requested name is registered.
	ErrToolNotFound = errors.New("tools: tool not found")
	// ErrToolNotAllowed indicates the actor role is not permitted to access the tool.
	ErrToolNotAllowed = errors.New("tools: tool not allowed for role")
	// ErrDuplicateTool indicates a tool with the same name is already registered.
	ErrDuplicateTool = errors.New("tools: duplicate tool name")
	// ErrInvalidTool indicates a nil, unnamed, or physically mixed tool implementation.
	ErrInvalidTool = errors.New("tools: invalid tool definition")
	// ErrInvalidToolSchema indicates a tool input JSON schema failed compilation at registration.
	ErrInvalidToolSchema = errors.New("tools: invalid tool input schema")
	// ErrInvalidToolArgs indicates tool call arguments failed JSON parsing or schema validation.
	ErrInvalidToolArgs = errors.New("tools: invalid tool arguments")
)

// Tool defines the shared metadata and role-whitelist contract for all agent tools.
type Tool interface {
	Name() string
	Description() string
	InputSchema() map[string]any
	AllowedRoles() []string
}

// ReadOnlyTool defines a side-effect-free, concurrency-safe inspection/calculation tool.
// It is physically isolated from ProposalTool and must never mutate business state.
type ReadOnlyTool interface {
	Tool
	IsReadOnly() bool
	Execute(ctx context.Context, tctx ToolContext, args json.RawMessage) (*ToolResult, error)
}

// ProposalTool defines a write-intent tool that strictly creates an approval proposal
// (returning ProposalID and preview payload) without directly mutating orders, stock,
// coupons, or payments.
type ProposalTool interface {
	Tool
	IsProposal() bool
	Propose(ctx context.Context, tctx ToolContext, args json.RawMessage) (*ToolResult, error)
}

// ToolContext carries authenticated actor and session context into every tool call.
type ToolContext struct {
	ActorUserID   string `json:"actor_user_id"`
	ActorRole     string `json:"actor_role"`
	SessionID     string `json:"session_id"`
	TraceID       string `json:"trace_id"`
	ActiveOrderID string `json:"active_order_id,omitempty"`
}

// ToolResult captures either read-only observation content or a newly created HITL proposal.
type ToolResult struct {
	Content    string         `json:"content"`
	ProposalID string         `json:"proposal_id,omitempty"`
	Proposal   any            `json:"proposal,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Untrusted  bool           `json:"untrusted,omitempty"`
}

type registeredTool struct {
	tool         Tool
	isReadOnly   bool
	allowedRoles map[string]struct{}
	rawSchema    json.RawMessage
	compiled     *jsonschema.Schema
}

// Registry stores physically isolated ReadOnlyTool and ProposalTool instances,
// pre-compiling every tool's JSON Schema at registration time and enforcing
// role-based whitelist pruning.
type Registry struct {
	mu      sync.RWMutex
	entries map[string]*registeredTool
	order   []string
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{
		entries: make(map[string]*registeredTool),
	}
}

// RegisterReadOnly registers a ReadOnlyTool and compiles its input JSON schema.
func (r *Registry) RegisterReadOnly(t ReadOnlyTool) error {
	if t == nil {
		return fmt.Errorf("%w: nil read-only tool", ErrInvalidTool)
	}
	if !t.IsReadOnly() {
		return fmt.Errorf("%w: tool %q IsReadOnly() must return true", ErrInvalidTool, t.Name())
	}
	if _, isProposal := any(t).(ProposalTool); isProposal {
		return fmt.Errorf("%w: tool %q cannot implement both ReadOnlyTool and ProposalTool", ErrInvalidTool, t.Name())
	}
	return r.register(t, true)
}

// RegisterProposal registers a ProposalTool and compiles its input JSON schema.
func (r *Registry) RegisterProposal(t ProposalTool) error {
	if t == nil {
		return fmt.Errorf("%w: nil proposal tool", ErrInvalidTool)
	}
	if !t.IsProposal() {
		return fmt.Errorf("%w: tool %q IsProposal() must return true", ErrInvalidTool, t.Name())
	}
	if _, isReadOnly := any(t).(ReadOnlyTool); isReadOnly {
		return fmt.Errorf("%w: tool %q cannot implement both ProposalTool and ReadOnlyTool", ErrInvalidTool, t.Name())
	}
	return r.register(t, false)
}

func (r *Registry) register(t Tool, isReadOnly bool) error {
	if r == nil {
		return fmt.Errorf("%w: nil registry", ErrInvalidTool)
	}

	name := strings.TrimSpace(t.Name())
	if name == "" {
		return fmt.Errorf("%w: tool name must not be empty", ErrInvalidTool)
	}

	schemaMap := t.InputSchema()
	if schemaMap == nil {
		return fmt.Errorf("%w: tool %q InputSchema() must not be nil", ErrInvalidToolSchema, name)
	}

	rawSchema, compiled, err := compileToolSchema(name, schemaMap)
	if err != nil {
		return err
	}

	allowed := make(map[string]struct{})
	for _, role := range t.AllowedRoles() {
		norm := normalizeRole(role)
		// Admin never has chat tools; ignore "admin" even if listed by mistake.
		if norm == "" || norm == RoleAdmin {
			continue
		}
		allowed[norm] = struct{}{}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.entries[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateTool, name)
	}

	r.entries[name] = &registeredTool{
		tool:         t,
		isReadOnly:   isReadOnly,
		allowedRoles: allowed,
		rawSchema:    rawSchema,
		compiled:     compiled,
	}
	r.order = append(r.order, name)
	return nil
}

func compileToolSchema(toolName string, schemaMap map[string]any) (json.RawMessage, *jsonschema.Schema, error) {
	rawBytes, err := json.Marshal(schemaMap)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: marshal schema for %q: %v", ErrInvalidToolSchema, toolName, err)
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(rawBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: decode schema for %q: %v", ErrInvalidToolSchema, toolName, err)
	}

	compiler := jsonschema.NewCompiler()
	resourceURL := fmt.Sprintf("tool://%s/input.schema.json", toolName)
	if err := compiler.AddResource(resourceURL, doc); err != nil {
		return nil, nil, fmt.Errorf("%w: add schema resource for %q: %v", ErrInvalidToolSchema, toolName, err)
	}
	compiled, err := compiler.Compile(resourceURL)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: compile schema for %q: %v", ErrInvalidToolSchema, toolName, err)
	}

	return json.RawMessage(rawBytes), compiled, nil
}

// ToolsForRole returns the OpenAI-compatible tool definitions permitted for role.
// Admin sessions are forcibly pruned to an empty slice.
func (r *Registry) ToolsForRole(role string) []llm.ToolDefinition {
	if r == nil {
		return []llm.ToolDefinition{}
	}

	normRole := normalizeRole(role)
	if normRole == "" || normRole == RoleAdmin {
		return []llm.ToolDefinition{}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	defs := make([]llm.ToolDefinition, 0, len(r.order))
	for _, name := range r.order {
		entry := r.entries[name]
		if _, ok := entry.allowedRoles[normRole]; !ok {
			continue
		}
		defs = append(defs, llm.ToolDefinition{
			Type: "function",
			Function: llm.FunctionDefinition{
				Name:        entry.tool.Name(),
				Description: entry.tool.Description(),
				Parameters:  bytes.Clone(entry.rawSchema),
			},
		})
	}
	return defs
}

// LookupForRole looks up a registered tool permitted for role.
// It returns (nil, false) for unregistered tools, admin role, or any disallowed role.
func (r *Registry) LookupForRole(role, name string) (Tool, bool) {
	t, err := r.AuthorizeForRole(role, name)
	if err != nil {
		return nil, false
	}
	return t, true
}

// AuthorizeForRole resolves a registered tool for role and distinguishes
// ErrToolNotFound from ErrToolNotAllowed.
func (r *Registry) AuthorizeForRole(role, name string) (Tool, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}

	normName := strings.TrimSpace(name)
	r.mu.RLock()
	entry, exists := r.entries[normName]
	r.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrToolNotFound, normName)
	}

	normRole := normalizeRole(role)
	if normRole == "" || normRole == RoleAdmin {
		return nil, fmt.Errorf("%w: role %q cannot invoke tool %q", ErrToolNotAllowed, role, normName)
	}
	if _, ok := entry.allowedRoles[normRole]; !ok {
		return nil, fmt.Errorf("%w: role %q cannot invoke tool %q", ErrToolNotAllowed, role, normName)
	}

	return entry.tool, nil
}

// ValidateArgs validates rawArgs against the pre-compiled JSON Schema for toolName
// and returns a concise, actionable error suitable for LLM self-correction.
func (r *Registry) ValidateArgs(toolName string, rawArgs json.RawMessage) error {
	if r == nil {
		return fmt.Errorf("%w: %s", ErrToolNotFound, toolName)
	}

	normName := strings.TrimSpace(toolName)
	r.mu.RLock()
	entry, exists := r.entries[normName]
	r.mu.RUnlock()

	if !exists {
		return fmt.Errorf("%w: %s", ErrToolNotFound, normName)
	}

	trimmed := bytes.TrimSpace(rawArgs)
	if len(trimmed) == 0 {
		return fmt.Errorf("%w: tool %q arguments must be a valid JSON value, got empty input", ErrInvalidToolArgs, normName)
	}
	if !json.Valid(trimmed) {
		return fmt.Errorf("%w: tool %q arguments contain invalid JSON syntax", ErrInvalidToolArgs, normName)
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(trimmed))
	if err != nil {
		return fmt.Errorf("%w: tool %q arguments could not be decoded: %v", ErrInvalidToolArgs, normName, err)
	}

	if err := entry.compiled.Validate(doc); err != nil {
		return fmt.Errorf("%w: tool %q arguments failed schema validation: %s", ErrInvalidToolArgs, normName, formatValidationError(err))
	}

	return nil
}

func formatValidationError(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return err.Error()
	}

	basic := ve.BasicOutput()
	if basic == nil || len(basic.Errors) == 0 {
		return ve.Error()
	}

	parts := make([]string, 0, len(basic.Errors))
	for _, unit := range basic.Errors {
		if unit.Error == nil {
			continue
		}
		loc := unit.InstanceLocation
		if loc == "" {
			loc = "$"
		}
		msg := unit.Error.String()
		if msg == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("at %s: %s", loc, msg))
		if len(parts) >= 5 {
			break
		}
	}
	if len(parts) == 0 {
		return ve.Error()
	}
	return strings.Join(parts, "; ")
}

func normalizeRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}
