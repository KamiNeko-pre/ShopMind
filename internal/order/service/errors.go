package service

import (
	"errors"
	"fmt"
)

// ErrOrderStateDrifted indicates the order's updated_at timestamp no longer matches
// the snapshot captured when an approval proposal was created.
var ErrOrderStateDrifted = errors.New("order state drifted since proposal creation")

// InsufficientStockError carries the offending product so the HTTP handler can return a
// structured 409 body the FE uses to reconcile the local cart.
type InsufficientStockError struct {
	ProductID string
	Requested int
}

func (e *InsufficientStockError) Error() string {
	return fmt.Sprintf("insufficient stock for product %s (requested %d)", e.ProductID, e.Requested)
}
