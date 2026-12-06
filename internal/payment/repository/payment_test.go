package repository

import (
	"context"
	"errors"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"goshop/internal/payment/model"
	"goshop/pkg/apperror"
	dbsMocks "goshop/pkg/dbs/mocks"
)

func newSQLMockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, m, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	g, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		SkipDefaultTransaction: true,
	})
	require.NoError(t, err)
	return g, m
}

func TestPaymentRepo_GetByOrderID_Found(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	rows := sqlmock.NewRows([]string{"id", "order_id"}).AddRow("p1", "o1")
	m.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "payments" WHERE order_id = $1`)).
		WithArgs("o1", 1).WillReturnRows(rows)

	p, err := NewPaymentRepository(dbm).GetByOrderID(context.Background(), "o1")
	require.NoError(t, err)
	require.Equal(t, "p1", p.ID)
}

func TestPaymentRepo_GetByOrderID_Error(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)
	m.ExpectQuery(`SELECT \* FROM "payments"`).WillReturnError(errors.New("boom"))

	_, err := NewPaymentRepository(dbm).GetByOrderID(context.Background(), "o1")
	require.Error(t, err)
}

func TestPaymentRepo_Create(t *testing.T) {
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("Create", mock.Anything, mock.Anything).Return(nil).Once()
	require.NoError(t, NewPaymentRepository(dbm).Create(context.Background(), &model.Payment{}))
}

func TestPaymentRepo_CreateIdempotent_Inserted(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectExec(`INSERT INTO "payments".*ON CONFLICT \("order_id"\) DO NOTHING`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	inserted, err := NewPaymentRepository(dbm).CreateIdempotent(context.Background(), &model.Payment{
		OrderID:          "o1",
		Provider:         "stripe",
		ProviderIntentID: "pi_1",
		Amount:           1000,
		Currency:         "usd",
	})
	require.NoError(t, err)
	require.True(t, inserted)
}

func TestPaymentRepo_CreateIdempotent_ConflictNoop(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectExec(`INSERT INTO "payments".*ON CONFLICT \("order_id"\) DO NOTHING`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	inserted, err := NewPaymentRepository(dbm).CreateIdempotent(context.Background(), &model.Payment{
		OrderID:          "o1",
		Provider:         "stripe",
		ProviderIntentID: "pi_1",
		Amount:           1000,
		Currency:         "usd",
	})
	require.NoError(t, err)
	require.False(t, inserted)
}

func TestPaymentRepo_CreateIdempotent_Error(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectExec(`INSERT INTO "payments"`).WillReturnError(errors.New("db failure"))

	inserted, err := NewPaymentRepository(dbm).CreateIdempotent(context.Background(), &model.Payment{
		OrderID:          "o1",
		Provider:         "stripe",
		ProviderIntentID: "pi_1",
		Amount:           1000,
		Currency:         "usd",
	})
	require.Error(t, err)
	require.False(t, inserted)
}

func TestPaymentRepo_Update(t *testing.T) {
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("Update", mock.Anything, mock.Anything).Return(nil).Once()
	require.NoError(t, NewPaymentRepository(dbm).Update(context.Background(), &model.Payment{}))
}

func TestPaymentRepo_RecordProviderEvent_Success(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectExec(`INSERT INTO "provider_events".*ON CONFLICT \("provider","event_id"\) DO NOTHING`).WillReturnResult(sqlmock.NewResult(1, 1))

	err := NewPaymentRepository(dbm).RecordProviderEvent(context.Background(), "stripe", "evt_1")
	require.NoError(t, err)
}

func TestPaymentRepo_RecordProviderEvent_DuplicateBecomesSentinel(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectExec(`INSERT INTO "provider_events".*ON CONFLICT \("provider","event_id"\) DO NOTHING`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := NewPaymentRepository(dbm).RecordProviderEvent(context.Background(), "stripe", "evt_1")
	require.ErrorIs(t, err, ErrEventAlreadyProcessed)
}

func TestPaymentRepo_RecordProviderEvent_UnexpectedDuplicatePropagates(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)
	m.ExpectExec(`INSERT INTO "provider_events"`).WillReturnError(gorm.ErrDuplicatedKey)

	err := NewPaymentRepository(dbm).RecordProviderEvent(context.Background(), "stripe", "evt_1")
	require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
}

func TestPaymentRepo_RecordProviderEvent_OtherErrorPropagates(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)
	m.ExpectExec(`INSERT INTO "provider_events"`).WillReturnError(errors.New("connection lost"))

	err := NewPaymentRepository(dbm).RecordProviderEvent(context.Background(), "stripe", "evt_1")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrEventAlreadyProcessed)
}

func TestIsDuplicateKey_NilFalse(t *testing.T) {
	require.False(t, isDuplicateKey(nil))
}

func TestContainsAny_EmptySubReturnsFalse(t *testing.T) {
	require.False(t, containsAny("hello", ""))
}

func TestIndexOf_NotFound(t *testing.T) {
	require.Equal(t, -1, indexOf("abc", "xyz"))
}

func TestIndexOf_Found(t *testing.T) {
	require.Equal(t, 1, indexOf("abc", "bc"))
}

func TestPaymentRepo_MarkRefundPendingInTx_Success(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	rows := sqlmock.NewRows([]string{"id", "order_id", "amount", "currency", "status"}).
		AddRow("pay-1", "ord-1", int64(2500), "usd", string(model.PaymentStatusSucceeded))
	m.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "payments" WHERE order_id = $1 AND deleted_at IS NULL ORDER BY "payments"."id" LIMIT $2 FOR UPDATE`)).
		WithArgs("ord-1", 1).
		WillReturnRows(rows)
	m.ExpectExec(regexp.QuoteMeta(`UPDATE "payments" SET "status"=$1,"updated_at"=$2 WHERE id = $3`)).
		WithArgs(string(model.PaymentStatusRefundPending), sqlmock.AnyArg(), "pay-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`INSERT INTO "payment_refunds"`).
		WillReturnResult(sqlmock.NewResult(1, 1))

	refund, err := NewPaymentRepository(dbm).MarkRefundPendingInTx(context.Background(), "ord-1", "prop-1", "idem-1", "damaged")
	require.NoError(t, err)
	require.NotNil(t, refund)
	require.NotEmpty(t, refund.ID)
	require.Equal(t, "ord-1", refund.OrderID)
	require.Equal(t, "pay-1", refund.PaymentID)
	require.Equal(t, "prop-1", refund.ProposalID)
	require.Equal(t, int64(2500), refund.Amount)
	require.Equal(t, "usd", refund.Currency)
	require.Equal(t, model.RefundStatusPending, refund.Status)
	require.Equal(t, "idem-1", refund.IdempotencyKey)
	require.NotNil(t, refund.Reason)
	require.Equal(t, "damaged", *refund.Reason)
}

func TestPaymentRepo_MarkRefundPendingInTx_InvalidInput(t *testing.T) {
	dbm := dbsMocks.NewDatabase(t)
	repo := NewPaymentRepository(dbm)

	_, err := repo.MarkRefundPendingInTx(context.Background(), "", "prop-1", "idem-1", "")
	require.ErrorIs(t, err, apperror.ErrBadRequest)
	_, err = repo.MarkRefundPendingInTx(context.Background(), "ord-1", "", "idem-1", "")
	require.ErrorIs(t, err, apperror.ErrBadRequest)
	_, err = repo.MarkRefundPendingInTx(context.Background(), "ord-1", "prop-1", "", "")
	require.ErrorIs(t, err, apperror.ErrBadRequest)
}

func TestPaymentRepo_MarkRefundPendingInTx_NotSucceeded(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	rows := sqlmock.NewRows([]string{"id", "order_id", "amount", "currency", "status"}).
		AddRow("pay-1", "ord-1", int64(2500), "usd", string(model.PaymentStatusPending))
	m.ExpectQuery(`SELECT \* FROM "payments".*FOR UPDATE`).WillReturnRows(rows)

	_, err := NewPaymentRepository(dbm).MarkRefundPendingInTx(context.Background(), "ord-1", "prop-1", "idem-1", "")
	require.ErrorIs(t, err, apperror.ErrInvalidStatus)
}

func TestPaymentRepo_MarkRefundPendingInTx_NotFound(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	m.ExpectQuery(`SELECT \* FROM "payments".*FOR UPDATE`).WillReturnError(gorm.ErrRecordNotFound)

	_, err := NewPaymentRepository(dbm).MarkRefundPendingInTx(context.Background(), "ord-1", "prop-1", "idem-1", "")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestPaymentRepo_MarkRefundPendingInTx_DuplicateConflict(t *testing.T) {
	g, m := newSQLMockDB(t)
	dbm := dbsMocks.NewDatabase(t)
	dbm.On("GetDB").Return(g)

	rows := sqlmock.NewRows([]string{"id", "order_id", "amount", "currency", "status"}).
		AddRow("pay-1", "ord-1", int64(2500), "usd", string(model.PaymentStatusSucceeded))
	m.ExpectQuery(`SELECT \* FROM "payments".*FOR UPDATE`).WillReturnRows(rows)
	m.ExpectExec(`UPDATE "payments" SET`).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec(`INSERT INTO "payment_refunds"`).WillReturnError(errors.New("duplicate key value violates unique constraint"))

	_, err := NewPaymentRepository(dbm).MarkRefundPendingInTx(context.Background(), "ord-1", "prop-1", "idem-1", "")
	require.Error(t, err)
	var appErr *apperror.AppError
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, apperror.ErrConflict.Code, appErr.Code)
}
