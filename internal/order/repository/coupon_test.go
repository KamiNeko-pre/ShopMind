package repository

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"goshop/internal/order/model"
	"goshop/pkg/apperror"
	"goshop/pkg/config"
	dbsMocks "goshop/pkg/dbs/mocks"
)

func newCouponSQLMockGormDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sql mock: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	gormDB, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		SkipDefaultTransaction: true,
	})
	if err != nil {
		t.Fatalf("failed to open gorm db: %v", err)
	}
	return gormDB, mock
}

type CouponRepositoryTestSuite struct {
	suite.Suite
	mockDB *dbsMocks.Database
	repo   CouponRepository
}

func (suite *CouponRepositoryTestSuite) SetupTest() {
	logger.Initialize(config.ProductionEnv)
	suite.mockDB = dbsMocks.NewDatabase(suite.T())
	suite.repo = NewCouponRepository(suite.mockDB)
}

func TestCouponRepositoryTestSuite(t *testing.T) {
	suite.Run(t, new(CouponRepositoryTestSuite))
}

func (suite *CouponRepositoryTestSuite) TestGetByCode() {
	tests := []struct {
		name    string
		code    string
		setup   func()
		wantErr bool
	}{
		{
			name: "Success",
			code: "SAVE10",
			setup: func() {
				suite.mockDB.On("FindOne", mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(1)
			},
		},
		{
			name: "Not found",
			code: "INVALID",
			setup: func() {
				suite.mockDB.On("FindOne", mock.Anything, mock.Anything, mock.Anything).Return(errors.New("not found")).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			coupon, err := suite.repo.GetByCode(context.Background(), tc.code)
			if tc.wantErr {
				suite.NotNil(err)
				suite.Nil(coupon)
			} else {
				suite.Nil(err)
				suite.NotNil(coupon)
			}
		})
	}
}

func (suite *CouponRepositoryTestSuite) TestCreate() {
	tests := []struct {
		name    string
		setup   func()
		wantErr bool
	}{
		{
			name: "Success",
			setup: func() {
				suite.mockDB.On("Create", mock.Anything, mock.Anything).Return(nil).Times(1)
			},
		},
		{
			name: "Duplicate",
			setup: func() {
				suite.mockDB.On("Create", mock.Anything, mock.Anything).Return(errors.New("duplicate")).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			coupon := &model.Coupon{Code: "SAVE10"}
			err := suite.repo.Create(context.Background(), coupon)
			if tc.wantErr {
				suite.NotNil(err)
			} else {
				suite.Nil(err)
			}
		})
	}
}

func (suite *CouponRepositoryTestSuite) TestIncrUsedCount() {
	tests := []struct {
		name      string
		setup     func()
		wantErr   bool
		wantErrIs error
	}{
		{
			name: "Success",
			setup: func() {
				gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
				sqlMock.ExpectExec(`UPDATE "coupons" SET "used_count"=used_count \+ 1 WHERE id = \$1 AND \(max_usage = 0 OR used_count < max_usage\) AND \(expires_at IS NULL OR expires_at > NOW\(\)\)`).
					WithArgs("c1").
					WillReturnResult(sqlmock.NewResult(0, 1))
				suite.mockDB.On("GetDB").Return(gormDB).Times(1)
			},
		},
		{
			name: "Max usage reached or expired returns ErrCouponMaxUsage",
			setup: func() {
				gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
				sqlMock.ExpectExec(".*").WillReturnResult(sqlmock.NewResult(0, 0))
				suite.mockDB.On("GetDB").Return(gormDB).Times(1)
			},
			wantErr:   true,
			wantErrIs: apperror.ErrCouponMaxUsage,
		},
		{
			name: "DB error",
			setup: func() {
				gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
				sqlMock.ExpectExec(".*").WillReturnError(errors.New("db error"))
				suite.mockDB.On("GetDB").Return(gormDB).Times(1)
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		suite.Run(tc.name, func() {
			suite.SetupTest()
			tc.setup()
			err := suite.repo.IncrUsedCount(context.Background(), "c1")
			if tc.wantErr {
				suite.NotNil(err)
				if tc.wantErrIs != nil {
					suite.ErrorIs(err, tc.wantErrIs)
				}
			} else {
				suite.Nil(err)
			}
		})
	}
}

func (suite *CouponRepositoryTestSuite) TestListActive() {
	now := time.Now()
	suite.Run("Success", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		rows := sqlmock.NewRows([]string{"id", "code", "discount_type", "discount_value"}).
			AddRow("c1", "PUBLIC10", "fixed", 10.0).
			AddRow("c2", "CMP-12345678", "fixed", 15.0)
		sqlMock.ExpectQuery(regexp.QuoteMeta(`SELECT * FROM "coupons" WHERE deleted_at IS NULL AND (expires_at IS NULL OR expires_at > $1) AND (max_usage = 0 OR used_count < max_usage) AND (assigned_user_id IS NULL OR assigned_user_id = '' OR assigned_user_id = $2) ORDER BY created_at DESC`)).
			WithArgs(now, "u1").
			WillReturnRows(rows)
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		got, err := suite.repo.ListActive(context.Background(), "u1", now)
		suite.NoError(err)
		suite.Len(got, 2)
		suite.Equal("PUBLIC10", got[0].Code)
	})

	suite.Run("DB error", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectQuery(`SELECT \* FROM "coupons"`).WillReturnError(errors.New("db error"))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		got, err := suite.repo.ListActive(context.Background(), "u1", now)
		suite.Error(err)
		suite.Nil(got)
	})
}

func (suite *CouponRepositoryTestSuite) TestIncrUsedCountForUser() {
	suite.Run("Success", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(`UPDATE "coupons" SET "used_count"=used_count \+ 1 WHERE id = \$1 AND deleted_at IS NULL AND \(max_usage = 0 OR used_count < max_usage\) AND \(expires_at IS NULL OR expires_at > NOW\(\)\) AND \(assigned_user_id IS NULL OR assigned_user_id = '' OR assigned_user_id = \$2\)`).
			WithArgs("c1", "u1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u1")
		suite.NoError(err)
	})

	suite.Run("Ownership mismatch returns ErrForbidden", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(`UPDATE "coupons"`).WithArgs("c1", "u2").WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectQuery(`SELECT "assigned_user_id" FROM "coupons"`).
			WithArgs("c1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"assigned_user_id"}).AddRow("u1"))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u2")
		suite.ErrorIs(err, apperror.ErrForbidden)
	})

	suite.Run("Max usage reached returns ErrCouponMaxUsage", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(`UPDATE "coupons"`).WithArgs("c1", "u1").WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectQuery(`SELECT "assigned_user_id" FROM "coupons"`).
			WithArgs("c1", 1).
			WillReturnRows(sqlmock.NewRows([]string{"assigned_user_id"}).AddRow("u1"))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u1")
		suite.ErrorIs(err, apperror.ErrCouponMaxUsage)
	})

	suite.Run("DB error", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(`UPDATE "coupons"`).WillReturnError(errors.New("db error"))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u1")
		suite.Error(err)
	})

	suite.Run("Ownership lookup DB error propagates instead of ErrCouponMaxUsage", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		lookupErr := errors.New("lookup connection timeout")
		sqlMock.ExpectExec(`UPDATE "coupons"`).WithArgs("c1", "u1").WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectQuery(`SELECT "assigned_user_id" FROM "coupons"`).
			WithArgs("c1", 1).
			WillReturnError(lookupErr)
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u1")
		suite.ErrorIs(err, lookupErr)
		suite.NotErrorIs(err, apperror.ErrCouponMaxUsage)
	})

	suite.Run("Not found on ownership lookup returns ErrCouponMaxUsage", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(`UPDATE "coupons"`).WithArgs("c1", "u1").WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectQuery(`SELECT "assigned_user_id" FROM "coupons"`).
			WithArgs("c1", 1).
			WillReturnError(gorm.ErrRecordNotFound)
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IncrUsedCountForUser(context.Background(), "c1", "u1")
		suite.ErrorIs(err, apperror.ErrCouponMaxUsage)
	})
}

func (suite *CouponRepositoryTestSuite) TestIssueCompensationCouponInTx() {
	uid := "u1"
	pid := "prop-1"
	newCoupon := func() *model.Coupon {
		return &model.Coupon{
			DiscountType:     model.DiscountTypeFixed,
			DiscountValue:    15,
			MaxUsage:         1,
			AssignedUserID:   &uid,
			SourceProposalID: &pid,
		}
	}

	suite.Run("Nil coupon rejected", func() {
		suite.SetupTest()
		err := suite.repo.IssueCompensationCouponInTx(context.Background(), nil)
		suite.Error(err)
	})

	suite.Run("Success on first attempt generates CMP code", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(regexp.QuoteMeta("SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnResult(sqlmock.NewResult(1, 1))
		sqlMock.ExpectExec(regexp.QuoteMeta("RELEASE SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		c := newCoupon()
		err := suite.repo.IssueCompensationCouponInTx(context.Background(), c)
		suite.NoError(err)
		suite.True(strings.HasPrefix(c.Code, "CMP-"))
		suite.Len(c.Code, len("CMP-")+8)
		suite.NoError(sqlMock.ExpectationsWereMet())
	})

	suite.Run("Retries on idx_coupons_code 23505 reusing single savepoint and succeeds", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		codeConflict := &pgconn.PgError{Code: "23505", ConstraintName: "idx_coupons_code"}

		sqlMock.ExpectExec(regexp.QuoteMeta("SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnError(codeConflict)
		sqlMock.ExpectExec(regexp.QuoteMeta("ROLLBACK TO SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnResult(sqlmock.NewResult(1, 1))
		sqlMock.ExpectExec(regexp.QuoteMeta("RELEASE SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		c := newCoupon()
		c.Code = "CMP-INITIAL1"
		err := suite.repo.IssueCompensationCouponInTx(context.Background(), c)
		suite.NoError(err)
		suite.NotEqual("CMP-INITIAL1", c.Code)
		suite.True(strings.HasPrefix(c.Code, "CMP-"))
		suite.NoError(sqlMock.ExpectationsWereMet())
	})

	suite.Run("Exhausts max retries on idx_coupons_code rolls back and releases savepoint", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		codeConflict := &pgconn.PgError{Code: "23505", ConstraintName: "idx_coupons_code"}

		sqlMock.ExpectExec(regexp.QuoteMeta("SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		for i := 0; i <= maxCompensationCouponCodeRetries; i++ {
			sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnError(codeConflict)
			sqlMock.ExpectExec(regexp.QuoteMeta("ROLLBACK TO SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		}
		sqlMock.ExpectExec(regexp.QuoteMeta("RELEASE SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IssueCompensationCouponInTx(context.Background(), newCoupon())
		suite.Error(err)
		var appErr *apperror.AppError
		suite.ErrorAs(err, &appErr)
		suite.Equal(apperror.ErrConflict.Code, appErr.Code)
		suite.NoError(sqlMock.ExpectationsWereMet())
	})

	suite.Run("Source proposal conflict rolls back and releases savepoint immediately", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		propConflict := &pgconn.PgError{Code: "23505", ConstraintName: "idx_coupons_source_proposal_id"}

		sqlMock.ExpectExec(regexp.QuoteMeta("SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnError(propConflict)
		sqlMock.ExpectExec(regexp.QuoteMeta("ROLLBACK TO SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(regexp.QuoteMeta("RELEASE SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IssueCompensationCouponInTx(context.Background(), newCoupon())
		suite.Error(err)
		var appErr *apperror.AppError
		suite.ErrorAs(err, &appErr)
		suite.Equal(apperror.ErrConflict.Code, appErr.Code)
		suite.NoError(sqlMock.ExpectationsWereMet())
	})

	suite.Run("Other DB error rolls back and releases savepoint immediately", func() {
		suite.SetupTest()
		gormDB, sqlMock := newCouponSQLMockGormDB(suite.T())
		sqlMock.ExpectExec(regexp.QuoteMeta("SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(`INSERT INTO "coupons"`).WillReturnError(errors.New("connection lost"))
		sqlMock.ExpectExec(regexp.QuoteMeta("ROLLBACK TO SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		sqlMock.ExpectExec(regexp.QuoteMeta("RELEASE SAVEPOINT cmp_coupon_sp")).WillReturnResult(sqlmock.NewResult(0, 0))
		suite.mockDB.On("GetDB").Return(gormDB).Times(1)

		err := suite.repo.IssueCompensationCouponInTx(context.Background(), newCoupon())
		suite.Error(err)
		suite.NoError(sqlMock.ExpectationsWereMet())
	})
}
