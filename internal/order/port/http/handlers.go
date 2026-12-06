package http

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"

	"goshop/internal/order/domain"
	"goshop/internal/order/model"
	"goshop/internal/order/service"
	"goshop/pkg/apperror"
	"goshop/pkg/response"
)

type OrderHandler struct {
	service service.OrderService
}

func NewOrderHandler(service service.OrderService) *OrderHandler {
	return &OrderHandler{
		service: service,
	}
}

// PlaceOrder godoc
//
//	@Summary	place order
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		_	body		domain.PlaceOrderReq	true	"Body"
//	@Param		Idempotency-Key	header	string	false	"Retry key for this checkout"
//	@Success	200	{object}	domain.Order
//	@Router		/api/v1/orders [post]
func (a *OrderHandler) PlaceOrder(c *gin.Context) {
	var req domain.PlaceOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		logger.Error("Failed to get body", err)
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	req.UserID = c.GetString("userId")
	req.IdempotencyKey = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if req.UserID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}

	order, err := a.service.PlaceOrder(c.Request.Context(), &req)
	if err != nil {
		var stockErr *service.InsufficientStockError
		if errors.As(err, &stockErr) {
			response.JSON(c, http.StatusConflict, gin.H{
				"error": gin.H{
					"code":    "INSUFFICIENT_STOCK",
					"message": stockErr.Error(),
					"details": gin.H{
						"product_id": stockErr.ProductID,
						"requested":  stockErr.Requested,
					},
				},
			})
			return
		}
		logger.Error("Failed to create OrderHandler: ", err.Error())
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, domain.OrderFromModel(order))
}

// GetOrders godoc
//
//	@Summary	get my orders
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		_	query		domain.ListOrderReq	true	"Query"
//	@Success	200	{object}	domain.ListOrderRes
//	@Router		/api/v1/orders [get]
func (a *OrderHandler) GetOrders(c *gin.Context) {
	var req domain.ListOrderReq
	if err := c.ShouldBindQuery(&req); err != nil {
		logger.Error("Failed to parse request req: ", err)
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	req.UserID = c.GetString("userId")
	if req.UserID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}

	orders, pagination, err := a.service.GetMyOrders(c.Request.Context(), &req)
	if err != nil {
		logger.Error("Failed to get orders: ", err)
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, domain.ListOrderRes{
		Orders:     domain.OrdersFromModel(orders),
		Pagination: pagination,
	})
}

// GetAdminOrders godoc
//
//	@Summary	get all orders (admin)
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		_	query		domain.ListOrderReq	true	"Query"
//	@Success	200	{object}	domain.ListOrderRes
//	@Router		/api/v1/admin/orders [get]
func (a *OrderHandler) GetAdminOrders(c *gin.Context) {
	var req domain.ListOrderReq
	if err := c.ShouldBindQuery(&req); err != nil {
		logger.Error("Failed to parse request req: ", err)
		apperror.Wrap(apperror.ErrBadRequest, err).HTTPError(c)
		return
	}

	orders, pagination, err := a.service.GetAllOrders(c.Request.Context(), &req)
	if err != nil {
		logger.Error("Failed to get admin orders: ", err)
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, domain.ListOrderRes{
		Orders:     domain.AdminOrdersFromModel(orders),
		Pagination: pagination,
	})
}

// GetOrderByID godoc
//
//	@Summary	get order details
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		id	path		string	true	"Order ID"
//	@Success	200	{object}	domain.Order
//	@Router		/api/v1/orders/{id} [get]
func (a *OrderHandler) GetOrderByID(c *gin.Context) {
	userId := c.GetString("userId")
	if userId == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}

	orderId := c.Param("id")
	if orderId == "" {
		apperror.WrapMessage(apperror.ErrBadRequest, nil, "Missing order ID").HTTPError(c)
		return
	}

	order, err := a.service.GetOrderForActor(c.Request.Context(), orderId, userId, c.GetString("role"))
	if err != nil {
		logger.Errorf("Failed to get order, id: %s, error: %s ", orderId, err)
		apperror.ToHTTPError(c, err, http.StatusNotFound, apperror.ErrNotFound.Message)
		return
	}

	response.JSON(c, http.StatusOK, domain.OrderFromModel(order))
}

// UpdateOrderStatus godoc
//
//	@Summary	update order status (admin)
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		id		path	string	true	"Order ID"
//	@Param		status	query	string	true	"New status"
//	@Router		/api/v1/orders/{id}/status [put]
func (a *OrderHandler) UpdateOrderStatus(c *gin.Context) {
	orderID := c.Param("id")
	if orderID == "" {
		apperror.WrapMessage(apperror.ErrBadRequest, nil, "Missing order ID").HTTPError(c)
		return
	}

	status := model.OrderStatus(c.Query("status"))
	if !status.IsValid() {
		apperror.WrapMessage(apperror.ErrBadRequest, nil, "Invalid status").HTTPError(c)
		return
	}

	order, err := a.service.UpdateOrderStatus(c.Request.Context(), orderID, status)
	if err != nil {
		logger.Errorf("Failed to update order status, id: %s, error: %s", orderID, err)
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, domain.OrderFromModel(order))
}

// CancelOrder godoc
//
//	@Summary	cancel order
//	@Tags		orders
//	@Produce	json
//	@Security	ApiKeyAuth
//	@Param		id	path	string	true	"Order ID"
//	@Router		/api/v1/orders/{id}/cancel [put]
func (a *OrderHandler) CancelOrder(c *gin.Context) {
	userID := c.GetString("userId")
	if userID == "" {
		apperror.ErrUnauthorized.HTTPError(c)
		return
	}

	orderID := c.Param("id")
	if orderID == "" {
		apperror.WrapMessage(apperror.ErrBadRequest, nil, "Missing order ID").HTTPError(c)
		return
	}

	order, err := a.service.CancelOrder(c.Request.Context(), orderID, userID)
	if err != nil {
		logger.Errorf("Failed to cancel order, id: %s, error: %s", orderID, err)
		apperror.ToHTTPError(c, err, http.StatusInternalServerError, "Something went wrong")
		return
	}

	response.JSON(c, http.StatusOK, domain.OrderFromModel(order))
}
