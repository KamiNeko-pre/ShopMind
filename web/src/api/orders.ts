import apiClient from './client'
import type {
  CreateOrderRequest,
  Order,
  OrdersQueryParams,
  PaginatedResponse,
} from '@/types'

export const ordersApi = {
  createOrder: async (data: CreateOrderRequest, idempotencyKey?: string): Promise<Order> => {
    const response = await apiClient.post('/orders', data, {
      headers: idempotencyKey ? { 'Idempotency-Key': idempotencyKey } : undefined,
    })
    return response.data.result
  },

  getOrders: async (
    params?: OrdersQueryParams
  ): Promise<PaginatedResponse<Order>> => {
    const response = await apiClient.get('/orders', { params })
    return {
      items: response.data.result.orders ?? [],
      pagination: response.data.result.pagination,
    }
  },

  getAdminOrders: async (
    params?: OrdersQueryParams
  ): Promise<PaginatedResponse<Order>> => {
    const response = await apiClient.get('/admin/orders', { params })
    return {
      items: response.data.result.orders ?? [],
      pagination: response.data.result.pagination,
    }
  },

  getOrder: async (id: string): Promise<Order> => {
    const response = await apiClient.get(`/orders/${id}`)
    return response.data.result
  },

  cancelOrder: async (id: string): Promise<Order> => {
    const response = await apiClient.put(`/orders/${id}/cancel`)
    return response.data.result
  },

  updateOrderStatus: async (id: string, status: string): Promise<Order> => {
    const response = await apiClient.put(`/orders/${id}/status`, null, {
      params: { status },
    })
    return response.data.result
  },

  resolveRefund: async (orderId: string, refundId: string, reference: string): Promise<void> => {
    await apiClient.put(`/admin/orders/${orderId}/refunds/${refundId}/resolution`, { reference })
  },
}
