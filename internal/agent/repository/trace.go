package repository

import (
	"context"
	"errors"

	"goshop/internal/agent/model"
	"goshop/pkg/dbs"
)

const defaultTraceListLimit = 20

// TraceRepository manages agent_traces and agent_spans persistence.
type TraceRepository interface {
	CreateTrace(ctx context.Context, trace *model.AgentTrace) error
	UpdateTrace(ctx context.Context, trace *model.AgentTrace) error
	AppendSpans(ctx context.Context, spans []*model.AgentSpan) error
	ListTraces(ctx context.Context, limit, offset int) ([]*model.AgentTrace, int64, error)
	GetTraceWithSpans(ctx context.Context, traceID string) (*model.AgentTrace, []*model.AgentSpan, error)
}

type traceRepo struct {
	db dbs.Database
}

// NewTraceRepository creates a TraceRepository backed by dbs.Database.
func NewTraceRepository(db dbs.Database) TraceRepository {
	return &traceRepo{db: db}
}

func (r *traceRepo) CreateTrace(ctx context.Context, trace *model.AgentTrace) error {
	if trace == nil {
		return errors.New("trace repository: trace is nil")
	}
	return r.db.GetDB().WithContext(ctx).Create(trace).Error
}

func (r *traceRepo) UpdateTrace(ctx context.Context, trace *model.AgentTrace) error {
	if trace == nil {
		return errors.New("trace repository: trace is nil")
	}
	return r.db.GetDB().WithContext(ctx).Save(trace).Error
}

func (r *traceRepo) AppendSpans(ctx context.Context, spans []*model.AgentSpan) error {
	if len(spans) == 0 {
		return nil
	}
	return r.db.GetDB().WithContext(ctx).Create(&spans).Error
}

func (r *traceRepo) ListTraces(ctx context.Context, limit, offset int) ([]*model.AgentTrace, int64, error) {
	if limit <= 0 {
		limit = defaultTraceListLimit
	}
	if offset < 0 {
		offset = 0
	}

	db := r.db.GetDB().WithContext(ctx).Model(&model.AgentTrace{})
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var traces []*model.AgentTrace
	if err := r.db.GetDB().WithContext(ctx).
		Order("created_at DESC").
		Limit(limit).
		Offset(offset).
		Find(&traces).Error; err != nil {
		return nil, 0, err
	}
	return traces, total, nil
}

func (r *traceRepo) GetTraceWithSpans(ctx context.Context, traceID string) (*model.AgentTrace, []*model.AgentSpan, error) {
	var trace model.AgentTrace
	if err := r.db.GetDB().WithContext(ctx).Where("id = ?", traceID).First(&trace).Error; err != nil {
		return nil, nil, err
	}

	var spans []*model.AgentSpan
	if err := r.db.GetDB().WithContext(ctx).
		Where("trace_id = ?", traceID).
		Order("step_no ASC, created_at ASC").
		Find(&spans).Error; err != nil {
		return nil, nil, err
	}

	return &trace, spans, nil
}
