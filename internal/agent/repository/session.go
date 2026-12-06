package repository

import (
	"context"
	"errors"

	"gorm.io/gorm/clause"

	"goshop/internal/agent/model"
	"goshop/pkg/dbs"
)

// SessionRepository manages agent_sessions and agent_messages persistence.
type SessionRepository interface {
	Create(ctx context.Context, session *model.AgentSession) error
	GetByID(ctx context.Context, id string) (*model.AgentSession, error)
	UpdateStatus(ctx context.Context, id, status string) error
	UpdateActiveOrder(ctx context.Context, id string, activeOrderID *string) error
	AppendMessage(ctx context.Context, msg *model.AgentMessage) error
	AppendMessages(ctx context.Context, sessionID string, messages []*model.AgentMessage) error
	ListMessages(ctx context.Context, sessionID string) ([]*model.AgentMessage, error)
}

type sessionRepo struct {
	db dbs.Database
}

// NewSessionRepository creates a SessionRepository backed by dbs.Database.
func NewSessionRepository(db dbs.Database) SessionRepository {
	return &sessionRepo{db: db}
}

func (r *sessionRepo) Create(ctx context.Context, session *model.AgentSession) error {
	if session == nil {
		return errors.New("session repository: session is nil")
	}
	return r.db.GetDB().WithContext(ctx).Create(session).Error
}

func (r *sessionRepo) GetByID(ctx context.Context, id string) (*model.AgentSession, error) {
	var session model.AgentSession
	if err := r.db.GetDB().WithContext(ctx).Where("id = ?", id).First(&session).Error; err != nil {
		return nil, err
	}
	return &session, nil
}

func (r *sessionRepo) UpdateStatus(ctx context.Context, id, status string) error {
	return r.db.GetDB().WithContext(ctx).
		Model(&model.AgentSession{}).
		Where("id = ?", id).
		Update("status", status).Error
}

func (r *sessionRepo) UpdateActiveOrder(ctx context.Context, id string, activeOrderID *string) error {
	return r.db.GetDB().WithContext(ctx).
		Model(&model.AgentSession{}).
		Where("id = ?", id).
		Update("active_order_id", activeOrderID).Error
}

func (r *sessionRepo) AppendMessage(ctx context.Context, msg *model.AgentMessage) error {
	if msg == nil {
		return errors.New("session repository: message is nil")
	}
	if msg.Seq > 0 {
		return r.db.GetDB().WithContext(ctx).Create(msg).Error
	}
	return r.AppendMessages(ctx, msg.SessionID, []*model.AgentMessage{msg})
}

func (r *sessionRepo) AppendMessages(ctx context.Context, sessionID string, messages []*model.AgentMessage) error {
	if len(messages) == 0 {
		return nil
	}
	return r.db.RunInTx(ctx, func(txDB dbs.Database) error {
		db := txDB.GetDB().WithContext(ctx)
		var session model.AgentSession
		if err := db.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", sessionID).First(&session).Error; err != nil {
			return err
		}
		var nextSeq int
		if err := db.
			Model(&model.AgentMessage{}).
			Select("COALESCE(MAX(seq), 0) + 1").
			Where("session_id = ?", sessionID).
			Scan(&nextSeq).Error; err != nil {
			return err
		}
		if nextSeq <= 0 {
			nextSeq = 1
		}
		for i, msg := range messages {
			msg.SessionID = sessionID
			msg.Seq = nextSeq + i
		}
		return db.Create(&messages).Error
	})
}

func (r *sessionRepo) ListMessages(ctx context.Context, sessionID string) ([]*model.AgentMessage, error) {
	var messages []*model.AgentMessage
	if err := r.db.GetDB().WithContext(ctx).
		Where("session_id = ?", sessionID).
		Order("seq ASC").
		Find(&messages).Error; err != nil {
		return nil, err
	}
	return messages, nil
}
