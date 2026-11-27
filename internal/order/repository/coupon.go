package repository

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"goshop/internal/order/model"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
)

const (
	// maxCompensationCouponCodeRetries caps SAVEPOINT retries when generating CMP-XXXXXXXX codes.
	// With 8 uppercase alphanumeric characters (36^8 ≈ 2.82e12 combinations), 3 retries make
	// exhaustion virtually impossible while preventing unbounded transaction loops.
	maxCompensationCouponCodeRetries = 3
	compensationCodeAlphabet         = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	compensationCodeRandomLen        = 8
)

//go:generate mockery --name=CouponRepository
type CouponRepository interface {
	GetByCode(ctx context.Context, code string) (*model.Coupon, error)
	Create(ctx context.Context, coupon *model.Coupon) error
	IncrUsedCount(ctx context.Context, id string) error
	ListActive(ctx context.Context, userID string, now time.Time) ([]*model.Coupon, error)
	IncrUsedCountForUser(ctx context.Context, id, userID string) error
	IssueCompensationCouponInTx(ctx context.Context, c *model.Coupon) error
}

type couponRepo struct {
	db dbs.Database
}

func NewCouponRepository(db dbs.Database) CouponRepository {
	return &couponRepo{db: db}
}

func (r *couponRepo) GetByCode(ctx context.Context, code string) (*model.Coupon, error) {
	var coupon model.Coupon
	if err := r.db.FindOne(ctx, &coupon, dbs.WithQuery(dbs.NewQuery("code = ?", code))); err != nil {
		return nil, err
	}
	return &coupon, nil
}

func (r *couponRepo) Create(ctx context.Context, coupon *model.Coupon) error {
	return r.db.Create(ctx, coupon)
}

func (r *couponRepo) IncrUsedCount(ctx context.Context, id string) error {
	result := r.db.GetDB().WithContext(ctx).
		Model(&model.Coupon{}).
		Where("id = ? AND (max_usage = 0 OR used_count < max_usage) AND (expires_at IS NULL OR expires_at > NOW())", id).
		UpdateColumn("used_count", gorm.Expr("used_count + 1"))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return apperror.ErrCouponMaxUsage
	}
	return nil
}

func (r *couponRepo) ListActive(ctx context.Context, userID string, now time.Time) ([]*model.Coupon, error) {
	var coupons []*model.Coupon
	err := r.db.GetDB().WithContext(ctx).
		Where("deleted_at IS NULL").
		Where("expires_at IS NULL OR expires_at > ?", now).
		Where("max_usage = 0 OR used_count < max_usage").
		Where("assigned_user_id IS NULL OR assigned_user_id = '' OR assigned_user_id = ?", userID).
		Order("created_at DESC").
		Find(&coupons).Error
	if err != nil {
		return nil, err
	}
	return coupons, nil
}

func (r *couponRepo) IncrUsedCountForUser(ctx context.Context, id, userID string) error {
	db := r.db.GetDB().WithContext(ctx)
	result := db.Model(&model.Coupon{}).
		Where("id = ? AND deleted_at IS NULL AND (max_usage = 0 OR used_count < max_usage) AND (expires_at IS NULL OR expires_at > NOW()) AND (assigned_user_id IS NULL OR assigned_user_id = '' OR assigned_user_id = ?)", id, userID).
		UpdateColumn("used_count", gorm.Expr("used_count + 1"))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		var existing model.Coupon
		err := db.Select("assigned_user_id").Where("id = ? AND deleted_at IS NULL", id).First(&existing).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperror.ErrCouponMaxUsage
			}
			return err
		}
		if existing.AssignedUserID != nil && *existing.AssignedUserID != "" && *existing.AssignedUserID != userID {
			return apperror.ErrForbidden
		}
		return apperror.ErrCouponMaxUsage
	}
	return nil
}

func (r *couponRepo) IssueCompensationCouponInTx(ctx context.Context, c *model.Coupon) error {
	if c == nil {
		return errors.New("issue compensation coupon: coupon is nil")
	}
	if c.Code == "" {
		code, err := generateCompensationCouponCode()
		if err != nil {
			return err
		}
		c.Code = code
	}

	db := r.db.GetDB().WithContext(ctx)
	if err := db.Exec("SAVEPOINT cmp_coupon_sp").Error; err != nil {
		return err
	}

	for attempt := 0; attempt <= maxCompensationCouponCodeRetries; attempt++ {
		err := db.Create(c).Error
		if err == nil {
			if relErr := db.Exec("RELEASE SAVEPOINT cmp_coupon_sp").Error; relErr != nil {
				return relErr
			}
			return nil
		}

		// Always roll back to the savepoint on error so the caller's outer transaction
		// never stays in SQLSTATE 25P02 (aborted transaction) regardless of exit path.
		if rbErr := db.Exec("ROLLBACK TO SAVEPOINT cmp_coupon_sp").Error; rbErr != nil {
			return rbErr
		}

		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			if pgErr.ConstraintName == "idx_coupons_code" && attempt < maxCompensationCouponCodeRetries {
				code, genErr := generateCompensationCouponCode()
				if genErr != nil {
					_ = db.Exec("RELEASE SAVEPOINT cmp_coupon_sp").Error
					return genErr
				}
				c.Code = code
				continue
			}
			if relErr := db.Exec("RELEASE SAVEPOINT cmp_coupon_sp").Error; relErr != nil {
				return relErr
			}
			return apperror.Wrap(apperror.ErrConflict, err)
		}
		if relErr := db.Exec("RELEASE SAVEPOINT cmp_coupon_sp").Error; relErr != nil {
			return relErr
		}
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return apperror.Wrap(apperror.ErrConflict, err)
		}
		return err
	}
	return apperror.ErrConflict
}

func generateCompensationCouponCode() (string, error) {
	buf := make([]byte, compensationCodeRandomLen)
	maxIdx := big.NewInt(int64(len(compensationCodeAlphabet)))
	for i := range buf {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", err
		}
		buf[i] = compensationCodeAlphabet[n.Int64()]
	}
	return "CMP-" + string(buf), nil
}
