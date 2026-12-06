package service

import (
	"errors"
	"fmt"
	"net/http"

	"google.golang.org/grpc/codes"

	"goshop/pkg/apperror"
)

// ErrOrderStateDrifted indicates the order's updated_at timestamp no longer matches
// the snapshot captured when an approval proposal was created.
var ErrOrderStateDrifted = errors.New("order state drifted since proposal creation")

// ErrQuoteChanged requires the customer to review a fresh total before ordering.
var ErrQuoteChanged = apperror.New("QUOTE_CHANGED", "The total changed or exceeds the approved budget. Request a new quote before confirming.", http.StatusConflict, codes.FailedPrecondition)

var ErrOrderIdempotencyConflict = apperror.New("ORDER_IDEMPOTENCY_CONFLICT", "This checkout key was already used with different order details.", http.StatusConflict, codes.AlreadyExists)

// InsufficientStockError carries the offending product so the HTTP handler can return a
// structured 409 body the FE uses to reconcile the local cart.
type InsufficientStockError struct {
	ProductID string
	Requested int
}

func (e *InsufficientStockError) Error() string {
	return fmt.Sprintf("insufficient stock for product %s (requested %d)", e.ProductID, e.Requested)
}
