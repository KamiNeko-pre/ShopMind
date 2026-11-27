package repository

import (
	"context"

	"gorm.io/gorm"

	"goshop/internal/order/model"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
)

//go:generate mockery --name=CouponRepository
type CouponRepository interface {
	GetByCode(ctx context.Context, code string) (*model.Coupon, error)
	Create(ctx context.Context, coupon *model.Coupon) error
	IncrUsedCount(ctx context.Context, id string) error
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
