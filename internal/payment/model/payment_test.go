package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPaymentBeforeCreateGeneratesID(t *testing.T) {
	p := &Payment{}
	require.NoError(t, p.BeforeCreate(nil))
	require.NotEmpty(t, p.ID)
	require.Equal(t, PaymentStatusPending, p.Status)
}

func TestPaymentBeforeCreatePreservesExistingFields(t *testing.T) {
	p := &Payment{ID: "given", Status: PaymentStatusSucceeded}
	require.NoError(t, p.BeforeCreate(nil))
	require.Equal(t, "given", p.ID)
	require.Equal(t, PaymentStatusSucceeded, p.Status)
}

func TestPaymentStatusRefundPending(t *testing.T) {
	require.Equal(t, PaymentStatus("refund_pending"), PaymentStatusRefundPending)
}

func TestPaymentRefund_TableNameAndBeforeCreate(t *testing.T) {
	r := &PaymentRefund{}
	require.Equal(t, "payment_refunds", r.TableName())
	require.NoError(t, r.BeforeCreate(nil))
	require.NotEmpty(t, r.ID)
	require.Equal(t, RefundStatusPending, r.Status)

	r2 := &PaymentRefund{ID: "ref-1", Status: RefundStatusSucceeded}
	require.NoError(t, r2.BeforeCreate(nil))
	require.Equal(t, "ref-1", r2.ID)
	require.Equal(t, RefundStatusSucceeded, r2.Status)
}
