// Hand-written mock following the mockery testify template style.

package mocks

import (
	"context"

	mock "github.com/stretchr/testify/mock"

	"goshop/internal/payment/model"
)

func NewPaymentRepository(t interface {
	mock.TestingT
	Cleanup(func())
}) *PaymentRepository {
	m := &PaymentRepository{}
	m.Test(t)
	t.Cleanup(func() { m.AssertExpectations(t) })
	return m
}

type PaymentRepository struct {
	mock.Mock
}

func (_m *PaymentRepository) GetByOrderID(ctx context.Context, orderID string) (*model.Payment, error) {
	ret := _m.Called(ctx, orderID)
	var r0 *model.Payment
	if fn, ok := ret.Get(0).(func(context.Context, string) (*model.Payment, error)); ok {
		return fn(ctx, orderID)
	}
	if ret.Get(0) != nil {
		r0 = ret.Get(0).(*model.Payment)
	}
	return r0, ret.Error(1)
}

func (_m *PaymentRepository) Create(ctx context.Context, p *model.Payment) error {
	ret := _m.Called(ctx, p)
	if fn, ok := ret.Get(0).(func(context.Context, *model.Payment) error); ok {
		return fn(ctx, p)
	}
	return ret.Error(0)
}

func (_m *PaymentRepository) CreateIdempotent(ctx context.Context, p *model.Payment) (bool, error) {
	ret := _m.Called(ctx, p)
	if fn, ok := ret.Get(0).(func(context.Context, *model.Payment) (bool, error)); ok {
		return fn(ctx, p)
	}
	return ret.Bool(0), ret.Error(1)
}

func (_m *PaymentRepository) Update(ctx context.Context, p *model.Payment) error {
	ret := _m.Called(ctx, p)
	if fn, ok := ret.Get(0).(func(context.Context, *model.Payment) error); ok {
		return fn(ctx, p)
	}
	return ret.Error(0)
}

func (_m *PaymentRepository) RecordProviderEvent(ctx context.Context, provider, eventID string) error {
	ret := _m.Called(ctx, provider, eventID)
	if fn, ok := ret.Get(0).(func(context.Context, string, string) error); ok {
		return fn(ctx, provider, eventID)
	}
	return ret.Error(0)
}

func (_m *PaymentRepository) MarkRefundPendingInTx(ctx context.Context, orderID, proposalID, idempotencyKey, reason string) (*model.PaymentRefund, error) {
	ret := _m.Called(ctx, orderID, proposalID, idempotencyKey, reason)
	var r0 *model.PaymentRefund
	if fn, ok := ret.Get(0).(func(context.Context, string, string, string, string) (*model.PaymentRefund, error)); ok {
		return fn(ctx, orderID, proposalID, idempotencyKey, reason)
	}
	if ret.Get(0) != nil {
		r0 = ret.Get(0).(*model.PaymentRefund)
	}
	return r0, ret.Error(1)
}

func (_m *PaymentRepository) QueueLateRefundInTx(ctx context.Context, p *model.Payment) error {
	ret := _m.Called(ctx, p)
	if fn, ok := ret.Get(0).(func(context.Context, *model.Payment) error); ok {
		return fn(ctx, p)
	}
	return ret.Error(0)
}
