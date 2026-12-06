package http

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"

	"goshop/internal/payment/repository"
	"goshop/pkg/apperror"
)

type refundResolutionRequest struct {
	Reference string `json:"reference" binding:"required,max=200"`
}

// resolveFailedRefund godoc
//
//	@Summary	Record an alternative refund already sent to the customer (admin)
//	@Tags		payments
//	@Accept		json
//	@Security	ApiKeyAuth
//	@Param		id			path	string					true	"Order ID"
//	@Param		refund_id	path	string					true	"Refund ID"
//	@Param		body		body	refundResolutionRequest	true	"Alternative refund reference"
//	@Success	204
//	@Failure	409
//	@Router		/api/v1/admin/orders/{id}/refunds/{refund_id}/resolution [put]
func resolveFailedRefund(repo *repository.RefundRepository) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req refundResolutionRequest
		if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reference) == "" {
			apperror.WrapMessage(apperror.ErrBadRequest, err, "Enter a refund reference of up to 200 characters.").HTTPError(c)
			return
		}
		adminID := c.GetString("userId")
		if adminID == "" {
			apperror.ErrUnauthorized.HTTPError(c)
			return
		}
		if err := repo.ResolveFailed(c.Request.Context(), c.Param("id"), c.Param("refund_id"), adminID, strings.TrimSpace(req.Reference)); err != nil {
			logger.Errorf("Failed to record manual refund resolution for refund %s: %v", c.Param("refund_id"), err)
			apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Could not record the refund resolution.")
			return
		}
		c.Status(http.StatusNoContent)
	}
}
