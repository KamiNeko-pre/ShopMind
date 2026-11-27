package tools

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type stubReadOnlyTool struct {
	name   string
	roles  []string
	schema map[string]any
	readOK bool
}

func (s *stubReadOnlyTool) Name() string               { return s.name }
func (s *stubReadOnlyTool) Description() string        { return "stub read-only tool" }
func (s *stubReadOnlyTool) InputSchema() map[string]any { return s.schema }
func (s *stubReadOnlyTool) AllowedRoles() []string     { return s.roles }
func (s *stubReadOnlyTool) IsReadOnly() bool           { return s.readOK }
func (s *stubReadOnlyTool) Execute(_ context.Context, _ ToolContext, _ json.RawMessage) (*ToolResult, error) {
	return &ToolResult{Content: "ok"}, nil
}

type stubProposalTool struct {
	name   string
	roles  []string
	schema map[string]any
	propOK bool
}

func (s *stubProposalTool) Name() string                { return s.name }
func (s *stubProposalTool) Description() string         { return "stub proposal tool" }
func (s *stubProposalTool) InputSchema() map[string]any { return s.schema }
func (s *stubProposalTool) AllowedRoles() []string      { return s.roles }
func (s *stubProposalTool) IsProposal() bool            { return s.propOK }
func (s *stubProposalTool) Propose(_ context.Context, _ ToolContext, _ json.RawMessage) (*ToolResult, error) {
	return &ToolResult{Content: "proposed", ProposalID: "prop-1"}, nil
}

type hybridTool struct {
	stubReadOnlyTool
}

func (h *hybridTool) IsProposal() bool { return true }
func (h *hybridTool) Propose(_ context.Context, _ ToolContext, _ json.RawMessage) (*ToolResult, error) {
	return &ToolResult{ProposalID: "hybrid"}, nil
}

func validSearchSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"query"},
		"properties": map[string]any{
			"query": map[string]any{
				"type":      "string",
				"minLength": 1,
			},
			"limit": map[string]any{
				"type":    "integer",
				"minimum": 1,
				"maximum": 20,
			},
		},
	}
}

func TestRegistry_PhysicalIsolationAndSchemaCompile(t *testing.T) {
	reg := NewRegistry()

	// Reject hybrid tool implementing both interfaces.
	hybrid := &hybridTool{
		stubReadOnlyTool: stubReadOnlyTool{
			name:   "hybrid",
			roles:  []string{RoleCustomer},
			schema: validSearchSchema(),
			readOK: true,
		},
	}
	require.ErrorIs(t, reg.RegisterReadOnly(hybrid), ErrInvalidTool)
	require.ErrorIs(t, reg.RegisterProposal(hybrid), ErrInvalidTool)

	// Reject IsReadOnly() == false / IsProposal() == false.
	require.ErrorIs(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name: "ro_false", roles: []string{RoleCustomer}, schema: validSearchSchema(), readOK: false,
	}), ErrInvalidTool)
	require.ErrorIs(t, reg.RegisterProposal(&stubProposalTool{
		name: "prop_false", roles: []string{RoleCustomer}, schema: validSearchSchema(), propOK: false,
	}), ErrInvalidTool)

	// Reject nil or invalid JSON Schema at registration time (must not panic).
	require.ErrorIs(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name: "nil_schema", roles: []string{RoleCustomer}, schema: nil, readOK: true,
	}), ErrInvalidToolSchema)
	require.ErrorIs(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name:   "bad_schema",
		roles:  []string{RoleCustomer},
		readOK: true,
		schema: map[string]any{"type": "nonexistent_type"},
	}), ErrInvalidToolSchema)

	// Register valid ReadOnlyTool and ProposalTool, reject duplicate names.
	ro := &stubReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{RoleCustomer, RoleAdmin}, // admin must still be stripped!
		schema: validSearchSchema(),
		readOK: true,
	}
	prop := &stubProposalTool{
		name:   "propose_place_order",
		roles:  []string{RoleCustomer},
		schema: validSearchSchema(),
		propOK: true,
	}
	require.NoError(t, reg.RegisterReadOnly(ro))
	require.NoError(t, reg.RegisterProposal(prop))
	require.ErrorIs(t, reg.RegisterProposal(&stubProposalTool{
		name: "search_catalog", roles: []string{RoleCustomer}, schema: validSearchSchema(), propOK: true,
	}), ErrDuplicateTool)
}

func TestRegistry_RolePruningAndLookup(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{RoleCustomer, RoleAdmin},
		schema: validSearchSchema(),
		readOK: true,
	}))
	require.NoError(t, reg.RegisterProposal(&stubProposalTool{
		name:   "propose_place_order",
		roles:  []string{RoleCustomer},
		schema: validSearchSchema(),
		propOK: true,
	}))
	require.NoError(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name:   "internal_only",
		roles:  []string{"service"},
		schema: validSearchSchema(),
		readOK: true,
	}))

	// Admin MUST receive empty tool definitions and be denied lookup.
	adminDefs := reg.ToolsForRole(RoleAdmin)
	require.Empty(t, adminDefs)
	tool, ok := reg.LookupForRole(RoleAdmin, "search_catalog")
	require.False(t, ok)
	require.Nil(t, tool)
	_, err := reg.AuthorizeForRole(RoleAdmin, "search_catalog")
	require.ErrorIs(t, err, ErrToolNotAllowed)

	// Customer receives only customer-allowed tools in registration order.
	custDefs := reg.ToolsForRole(RoleCustomer)
	require.Len(t, custDefs, 2)
	require.Equal(t, "search_catalog", custDefs[0].Function.Name)
	require.Equal(t, "propose_place_order", custDefs[1].Function.Name)

	got, ok := reg.LookupForRole(RoleCustomer, "search_catalog")
	require.True(t, ok)
	_, isRO := got.(ReadOnlyTool)
	require.True(t, isRO)

	got, ok = reg.LookupForRole(RoleCustomer, "internal_only")
	require.False(t, ok)
	require.Nil(t, got)
	_, err = reg.AuthorizeForRole(RoleCustomer, "internal_only")
	require.ErrorIs(t, err, ErrToolNotAllowed)

	_, err = reg.AuthorizeForRole(RoleCustomer, "missing_tool")
	require.ErrorIs(t, err, ErrToolNotFound)
}

func TestRegistry_ValidateArgsAndConcurrency(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.RegisterReadOnly(&stubReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{RoleCustomer},
		schema: validSearchSchema(),
		readOK: true,
	}))

	require.NoError(t, reg.ValidateArgs("search_catalog", json.RawMessage(`{"query":"headphones","limit":5}`)))

	err := reg.ValidateArgs("search_catalog", json.RawMessage(`{"limit":"five"}`))
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrInvalidToolArgs))
	require.Contains(t, err.Error(), "search_catalog")

	err = reg.ValidateArgs("search_catalog", json.RawMessage(`{invalid`))
	require.ErrorIs(t, err, ErrInvalidToolArgs)

	err = reg.ValidateArgs("search_catalog", json.RawMessage(`   `))
	require.ErrorIs(t, err, ErrInvalidToolArgs)

	err = reg.ValidateArgs("unknown_tool", json.RawMessage(`{}`))
	require.ErrorIs(t, err, ErrToolNotFound)

	// Concurrent reads and validations under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = reg.ToolsForRole(RoleCustomer)
			_ = reg.ToolsForRole(RoleAdmin)
			_, _ = reg.LookupForRole(RoleCustomer, "search_catalog")
			_ = reg.ValidateArgs("search_catalog", json.RawMessage(`{"query":"mouse"}`))
		}()
	}
	wg.Wait()
}
