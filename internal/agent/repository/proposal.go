package repository

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm/clause"

	"goshop/internal/agent/model"
	"goshop/pkg/dbs"
)

const (
	constraintOneCompCouponPerOrder = "idx_agent_proposals_one_comp_coupon_per_order"
	defaultAdminQueueLimit          = 20
)

// ErrDuplicateCompensationProposal is returned when creating a second active or executed
// compensation coupon proposal for the same order_id.
var ErrDuplicateCompensationProposal = errors.New("duplicate compensation coupon proposal for order")

// ProposalRepository manages agent_action_proposals persistence and row-level locking.
type ProposalRepository interface {
	Create(ctx context.Context, p *model.AgentActionProposal) error
	GetByID(ctx context.Context, id string) (*model.AgentActionProposal, error)
	GetByIDForUpdate(ctx context.Context, txDB dbs.Database, id string) (*model.AgentActionProposal, error)
	UpdateInTx(ctx context.Context, txDB dbs.Database, p *model.AgentActionProposal) error
	ListBySession(ctx context.Context, sessionID string) ([]*model.AgentActionProposal, error)
	ListAdminQueue(ctx context.Context, status string, limit, offset int) ([]*model.AgentActionProposal, int64, error)
}

type proposalRepo struct {
	db dbs.Database
}

// NewProposalRepository creates a ProposalRepository backed by dbs.Database.
func NewProposalRepository(db dbs.Database) ProposalRepository {
	return &proposalRepo{db: db}
}

func (r *proposalRepo) Create(ctx context.Context, p *model.AgentActionProposal) error {
	if p == nil {
		return errors.New("proposal repository: proposal is nil")
	}
	err := r.db.GetDB().WithContext(ctx).Create(p).Error
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraintOneCompCouponPerOrder {
			return ErrDuplicateCompensationProposal
		}
		return err
	}
	return nil
}

func (r *proposalRepo) GetByID(ctx context.Context, id string) (*model.AgentActionProposal, error) {
	var p model.AgentActionProposal
	if err := r.db.GetDB().WithContext(ctx).Where("id = ?", id).First(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *proposalRepo) GetByIDForUpdate(ctx context.Context, txDB dbs.Database, id string) (*model.AgentActionProposal, error) {
	if txDB == nil {
		return nil, errors.New("proposal repository: txDB is nil")
	}
	var p model.AgentActionProposal
	if err := txDB.GetDB().WithContext(ctx).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ?", id).
		First(&p).Error; err != nil {
		return nil, err
	}
	return &p, nil
}

func (r *proposalRepo) UpdateInTx(ctx context.Context, txDB dbs.Database, p *model.AgentActionProposal) error {
	if txDB == nil {
		return errors.New("proposal repository: txDB is nil")
	}
	if p == nil {
		return errors.New("proposal repository: proposal is nil")
	}
	return txDB.GetDB().WithContext(ctx).Save(p).Error
}

func (r *proposalRepo) ListBySession(ctx context.Context, sessionID string) ([]*model.AgentActionProposal, error) {
	var proposals []*model.AgentActionProposal
	if err := r.db.GetDB().WithContext(ctx).
		Where("session_id = ?", sessionID).
		Order("created_at DESC").
		Find(&proposals).Error; err != nil {
		return nil, err
	}
	return proposals, nil
}

func (r *proposalRepo) ListAdminQueue(ctx context.Context, status string, limit, offset int) ([]*model.AgentActionProposal, int64, error) {
	if status == "" {
		status = model.ProposalStatusPending
	}
	if limit <= 0 {
		limit = defaultAdminQueueLimit
	}
	if offset < 0 {
		offset = 0
	}

	base := r.db.GetDB().WithContext(ctx).
		Model(&model.AgentActionProposal{}).
		Where("required_role = ? AND status = ?", model.RequiredRoleAdmin, status)

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var proposals []*model.AgentActionProposal
	if err := r.db.GetDB().WithContext(ctx).
		Where("required_role = ? AND status = ?", model.RequiredRoleAdmin, status).
		Order("created_at DESC").
		Limit(limit).
		Offset(offset).
		Find(&proposals).Error; err != nil {
		return nil, 0, err
	}
	return proposals, total, nil
}
