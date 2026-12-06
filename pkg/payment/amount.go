package payment

import (
	"math"
	"net/http"

	"google.golang.org/grpc/codes"

	"goshop/pkg/apperror"
)

// MinimumUSDChargeCents is Stripe's minimum charge for this USD checkout.
const MinimumUSDChargeCents = 50

var ErrAmountTooLow = apperror.New("PAYMENT_AMOUNT_TOO_LOW", "The total after discounts must be at least $0.50. Adjust the cart or coupon and try again.", http.StatusUnprocessableEntity, codes.FailedPrecondition)

func USDMinorUnits(amount float64) int64 {
	return int64(math.Round(amount * 100))
}
