package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"

	"goshop/internal/agent/model"
	"goshop/pkg/dbs"
)

type testDB struct {
	gormDB *gorm.DB
}

func (d *testDB) GetDB() *gorm.DB                                             { return d.gormDB }
func (d *testDB) AutoMigrate(...any) error                                    { return nil }
func (d *testDB) WithTransaction(func() error) error                          { return nil }
func (d *testDB) Create(context.Context, any) error                           { return nil }
func (d *testDB) CreateInBatches(context.Context, any, int) error             { return nil }
func (d *testDB) Update(context.Context, any) error                           { return nil }
func (d *testDB) Delete(context.Context, any, ...dbs.FindOption) error        { return nil }
func (d *testDB) FindById(context.Context, string, any) error                 { return nil }
func (d *testDB) FindOne(context.Context, any, ...dbs.FindOption) error       { return nil }
func (d *testDB) Find(context.Context, any, ...dbs.FindOption) error          { return nil }
func (d *testDB) Count(context.Context, any, *int64, ...dbs.FindOption) error { return nil }
func (d *testDB) RunInTx(ctx context.Context, fn func(txDB dbs.Database) error) error {
	return d.gormDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(&testDB{gormDB: tx})
	})
}

func newMockDB(t *testing.T) (dbs.Database, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: gormLogger.Default.LogMode(gormLogger.Silent),
	})
	require.NoError(t, err)
	return &testDB{gormDB: gdb}, mock
}

func TestProposalRepository_DuplicateCompCouponError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewProposalRepository(db)

	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "agent_action_proposals" SET .*WHERE .*action_type.*order_id.*status.*expires_at <=`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`INSERT INTO "agent_action_proposals"`).
		WillReturnError(&pgconn.PgError{
			Code:           "23505",
			ConstraintName: "idx_agent_proposals_one_comp_coupon_per_order",
		})
	mock.ExpectRollback()

	orderID := "order-1"
	err := repo.Create(context.Background(), &model.AgentActionProposal{
		SessionID:    "sess-1",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleAdmin,
		ActionType:   model.ActionTypeIssueCompCoupon,
		OrderID:      &orderID,
		PayloadJSON:  json.RawMessage(`{"order_id":"order-1"}`),
		ExpiresAt:    time.Now().Add(15 * time.Minute),
	})
	assert.ErrorIs(t, err, ErrDuplicateCompensationProposal)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestProposalRepository_GetByIDForUpdateUsesForUpdate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewProposalRepository(db)

	now := time.Now()
	rows := sqlmock.NewRows([]string{
		"id", "created_at", "updated_at", "session_id", "actor_user_id",
		"required_role", "action_type", "expected_order_status", "payload_json",
		"dry_run_result_json", "status", "expires_at",
	}).AddRow(
		"prop-1", now, now, "sess-1", "user-1",
		"admin", "refund_paid_order", "paid", []byte(`{}`),
		[]byte(`{}`), "pending_approval", now.Add(15*time.Minute),
	)

	mock.ExpectQuery(`SELECT \* FROM "agent_action_proposals" WHERE id = \$1 ORDER BY "agent_action_proposals"\."id" LIMIT \$2 FOR UPDATE`).
		WithArgs("prop-1", 1).
		WillReturnRows(rows)

	p, err := repo.GetByIDForUpdate(context.Background(), db, "prop-1")
	require.NoError(t, err)
	assert.Equal(t, "prop-1", p.ID)
	assert.Equal(t, model.ProposalStatusPending, p.Status)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestProposalRepository_ListAdminQueueDefaultsToPending(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewProposalRepository(db)

	mock.ExpectQuery(`SELECT count\(\*\) FROM "agent_action_proposals" WHERE required_role = \$1 AND .*expires_at >`).
		WithArgs(model.RequiredRoleAdmin, model.ProposalStatusPending, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

	now := time.Now()
	rows := sqlmock.NewRows([]string{
		"id", "created_at", "updated_at", "session_id", "actor_user_id",
		"required_role", "action_type", "expected_order_status", "payload_json",
		"dry_run_result_json", "status", "expires_at",
	}).AddRow(
		"prop-admin-1", now, now, "sess-1", "user-1",
		"admin", "refund_paid_order", "paid", []byte(`{}`),
		[]byte(`{}`), "pending_approval", now.Add(15*time.Minute),
	)

	mock.ExpectQuery(`SELECT \* FROM "agent_action_proposals" WHERE required_role = \$1 AND .*expires_at > .* ORDER BY created_at DESC LIMIT \$4`).
		WithArgs(model.RequiredRoleAdmin, model.ProposalStatusPending, sqlmock.AnyArg(), 20).
		WillReturnRows(rows)

	items, total, err := repo.ListAdminQueue(context.Background(), "", 0, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, items, 1)
	assert.Equal(t, "prop-admin-1", items[0].ID)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSessionRepository_AppendMessageAutoSeq(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewSessionRepository(db)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT.*FROM "agent_sessions".*FOR UPDATE`).
		WithArgs("sess-1", 1).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("sess-1"))
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(seq\), 0\) \+ 1 FROM "agent_messages" WHERE session_id = \$1`).
		WithArgs("sess-1").
		WillReturnRows(sqlmock.NewRows([]string{"coalesce"}).AddRow(3))
	mock.ExpectExec(`INSERT INTO "agent_messages"`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	msg := &model.AgentMessage{
		SessionID: "sess-1",
		Role:      model.MessageRoleUser,
		Content:   "hello",
	}
	err := repo.AppendMessage(context.Background(), msg)
	require.NoError(t, err)
	assert.Equal(t, 3, msg.Seq)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestTraceRepository_GetTraceWithSpans(t *testing.T) {
	db, mock := newMockDB(t)
	repo := NewTraceRepository(db)

	now := time.Now()
	mock.ExpectQuery(`SELECT \* FROM "agent_traces" WHERE id = \$1 ORDER BY "agent_traces"\."id" LIMIT \$2`).
		WithArgs("trace-1", 1).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "created_at", "session_id", "user_id", "request_text", "final_status",
		}).AddRow("trace-1", now, "sess-1", "user-1", "find headphones", model.TraceStatusAnswered))

	mock.ExpectQuery(`SELECT \* FROM "agent_spans" WHERE trace_id = \$1 ORDER BY step_no ASC, created_at ASC`).
		WithArgs("trace-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "created_at", "trace_id", "step_no", "span_type", "name", "status", "detail_json",
		}).AddRow("span-1", now, "trace-1", 1, model.SpanTypeLLM, "chat", model.SpanStatusOK, []byte(`{}`)))

	trace, spans, err := repo.GetTraceWithSpans(context.Background(), "trace-1")
	require.NoError(t, err)
	assert.Equal(t, "trace-1", trace.ID)
	require.Len(t, spans, 1)
	assert.Equal(t, "span-1", spans[0].ID)
	assert.NoError(t, mock.ExpectationsWereMet())
}
