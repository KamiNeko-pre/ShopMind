package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTableNames(t *testing.T) {
	assert.Equal(t, "agent_sessions", (AgentSession{}).TableName())
	assert.Equal(t, "agent_messages", (AgentMessage{}).TableName())
	assert.Equal(t, "agent_traces", (AgentTrace{}).TableName())
	assert.Equal(t, "agent_spans", (AgentSpan{}).TableName())
	assert.Equal(t, "agent_action_proposals", (AgentActionProposal{}).TableName())
}

func TestBeforeCreateGeneratesUUIDAndDefaults(t *testing.T) {
	sess := &AgentSession{UserID: "user-1", Role: RequiredRoleCustomer}
	require.NoError(t, sess.BeforeCreate(nil))
	_, err := uuid.Parse(sess.ID)
	assert.NoError(t, err)
	assert.Equal(t, SessionSceneGeneral, sess.Scene)
	assert.Equal(t, SessionStatusActive, sess.Status)

	msg := &AgentMessage{SessionID: sess.ID, Seq: 1, Role: MessageRoleUser, Content: "hi", ToolCallsJSON: json.RawMessage{}}
	require.NoError(t, msg.BeforeCreate(nil))
	_, err = uuid.Parse(msg.ID)
	assert.NoError(t, err)
	assert.Nil(t, msg.ToolCallsJSON)

	trace := &AgentTrace{SessionID: sess.ID, UserID: "user-1", RequestText: "hi", FinalStatus: TraceStatusAnswered}
	require.NoError(t, trace.BeforeCreate(nil))
	_, err = uuid.Parse(trace.ID)
	assert.NoError(t, err)

	span := &AgentSpan{TraceID: trace.ID, StepNo: 1, SpanType: SpanTypeLLM, Name: "chat", Status: SpanStatusOK}
	require.NoError(t, span.BeforeCreate(nil))
	_, err = uuid.Parse(span.ID)
	assert.NoError(t, err)
	assert.JSONEq(t, `{}`, string(span.DetailJSON))

	prop := &AgentActionProposal{
		SessionID:    sess.ID,
		ActorUserID:  "user-1",
		RequiredRole: RequiredRoleCustomer,
		ActionType:   ActionTypePlaceOrder,
		ExpiresAt:    time.Now().Add(15 * time.Minute),
		ResultJSON:   json.RawMessage{},
	}
	require.NoError(t, prop.BeforeCreate(nil))
	_, err = uuid.Parse(prop.ID)
	assert.NoError(t, err)
	assert.Equal(t, ProposalStatusPending, prop.Status)
	assert.JSONEq(t, `{}`, string(prop.PayloadJSON))
	assert.JSONEq(t, `{}`, string(prop.DryRunResultJSON))
	assert.Nil(t, prop.ResultJSON)
}

func TestPayloadRoundTrip(t *testing.T) {
	po := PlaceOrderPayload{
		Lines: []PlaceOrderLinePayload{
			{ProductID: "prod-004", Quantity: 1, UnitPrice: 349.99, ProductName: "Sony WH-1000XM5"},
		},
		CouponCode: "SAVE20",
	}
	raw, err := json.Marshal(po)
	require.NoError(t, err)
	var decodedPO PlaceOrderPayload
	require.NoError(t, json.Unmarshal(raw, &decodedPO))
	assert.Equal(t, po, decodedPO)

	ref := RefundPaidOrderPayload{
		OrderID:      "order-1",
		Reason:       "damaged",
		RefundAmount: 349.99,
		Currency:     "usd",
	}
	rawRef, err := json.Marshal(ref)
	require.NoError(t, err)
	var decodedRef RefundPaidOrderPayload
	require.NoError(t, json.Unmarshal(rawRef, &decodedRef))
	assert.Equal(t, ref, decodedRef)

	comp := IssueCompCouponPayload{
		OrderID:        "order-1",
		TargetUserID:   "user-1",
		DiscountType:   "fixed",
		DiscountValue:  50,
		MinOrderAmount: 100,
		Reason:         "price match",
		EvidenceID:     "cap_123",
		ExternalURL:    "https://price-bench.example/prod-004.html",
		ExternalPrice:  299.99,
		ExternalSource: "gorelay_replay",
	}
	rawComp, err := json.Marshal(comp)
	require.NoError(t, err)
	var decodedComp IssueCompCouponPayload
	require.NoError(t, json.Unmarshal(rawComp, &decodedComp))
	assert.Equal(t, comp, decodedComp)
}
