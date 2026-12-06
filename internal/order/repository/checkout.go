package repository

import (
	"context"
	"fmt"

	"goshop/pkg/dbs"
)

type CheckoutRequest struct {
	RequestHash string
	OrderID     string
}

// ClaimCheckout returns nil for a new claim, or the stored request for a replay.
// In PostgreSQL a concurrent insert waits until the competing transaction commits or rolls back.
func ClaimCheckout(ctx context.Context, txDB dbs.Database, userID, key, requestHash string) (*CheckoutRequest, error) {
	db := txDB.GetDB().WithContext(ctx)
	result := db.Exec(`INSERT INTO order_checkout_requests (user_id, idempotency_key, request_hash)
		VALUES (?, ?, ?) ON CONFLICT (user_id, idempotency_key) DO NOTHING`, userID, key, requestHash)
	if result.Error != nil || result.RowsAffected == 1 {
		return nil, result.Error
	}

	var checkout CheckoutRequest
	if err := db.Table("order_checkout_requests").
		Where("user_id = ? AND idempotency_key = ?", userID, key).Take(&checkout).Error; err != nil {
		return nil, err
	}
	return &checkout, nil
}

func CompleteCheckout(ctx context.Context, txDB dbs.Database, userID, key, orderID string) error {
	result := txDB.GetDB().WithContext(ctx).Exec(`UPDATE order_checkout_requests SET order_id = ?
		WHERE user_id = ? AND idempotency_key = ? AND order_id IS NULL`, orderID, userID, key)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("checkout claim missing for order %s", orderID)
	}
	return nil
}
