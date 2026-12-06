import { ChevronDown, Search } from 'lucide-react'
import { useState } from 'react'
import { Link } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { ordersApi } from '@/api/orders'
import LoadingSpinner from '@/components/LoadingSpinner'
import Pagination from '@/components/Pagination'
import type { Order, OrdersQueryParams } from '@/types'
import {
  ORDER_STATUSES,
  REFUND_STATUS_LABELS,
  formatRefundAmount,
  getOrderFinalPrice,
  getOrderStatusColor,
  getOrderStatusLabel,
  isOrderCancellable,
} from '@/utils/order'

export default function AdminOrdersPage() {
  const queryClient = useQueryClient()
  const [params, setParams] = useState<OrdersQueryParams>({ page: 1, limit: 20 })
  const [searchCode, setSearchCode] = useState('')
  const [updatingOrderId, setUpdatingOrderId] = useState<string | null>(null)
  const [manualRefund, setManualRefund] = useState<Order | null>(null)
  const [refundReference, setRefundReference] = useState('')

  const { data, isLoading } = useQuery({
    queryKey: ['admin-orders', params],
    queryFn: () => ordersApi.getAdminOrders(params),
  })

  const updateStatusMutation = useMutation({
    mutationFn: ({ id, status }: { id: string; status: string }) =>
      ordersApi.updateOrderStatus(id, status),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['admin-orders'] })
      setUpdatingOrderId(null)
      toast.success('Order status updated!')
    },
    onError: () => {
      toast.error('Failed to update order status')
      setUpdatingOrderId(null)
    },
  })

  const resolveRefundMutation = useMutation({
    mutationFn: ({ orderId, refundId, reference }: { orderId: string; refundId: string; reference: string }) =>
      ordersApi.resolveRefund(orderId, refundId, reference),
    onSuccess: (_, { orderId }) => {
      queryClient.invalidateQueries({ queryKey: ['admin-orders'] })
      queryClient.invalidateQueries({ queryKey: ['order', orderId] })
      setManualRefund(null)
      setRefundReference('')
      toast.success('Manual refund recorded')
    },
    onError: (error) => {
      const message = (error as { response?: { data?: { error?: { message?: string } } } }).response?.data?.error?.message
      queryClient.invalidateQueries({ queryKey: ['admin-orders'] })
      toast.error(message ?? 'Could not record the manual refund')
    },
  })
  const selectedRefund = manualRefund?.refund

  const handleSearch = () => {
    setParams((p) => ({ ...p, code: searchCode || undefined, page: 1 }))
  }

  const handleStatusChange = (order: Order, newStatus: string) => {
    if (newStatus === order.status) return
    setUpdatingOrderId(order.id)
    updateStatusMutation.mutate({ id: order.id, status: newStatus })
  }

  return (
    <div>
      <div className="flex items-center justify-between mb-6">
        <div>
          <h1 className="text-2xl font-bold text-gray-900">Orders</h1>
          {data && (
            <p className="text-sm text-gray-500">{data.pagination.total} total orders</p>
          )}
        </div>
      </div>

      {/* Filters */}
      <div className="flex flex-wrap gap-2 mb-5">
        <div className="relative flex-1 max-w-sm">
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-gray-400" />
          <input
            type="text"
            placeholder="Search by order code..."
            value={searchCode}
            onChange={(e) => setSearchCode(e.target.value)}
            onKeyDown={(e) => e.key === 'Enter' && handleSearch()}
            className="input pl-9"
          />
        </div>
        <select
          value={params.status || ''}
          onChange={(e) =>
            setParams((p) => ({ ...p, status: e.target.value || undefined, page: 1 }))
          }
          className="input w-44"
        >
          <option value="">All Statuses</option>
          {ORDER_STATUSES.map((s) => (
            <option key={s} value={s}>
              {getOrderStatusLabel(s)}
            </option>
          ))}
        </select>
        <button onClick={handleSearch} className="btn-primary">
          Search
        </button>
        <label className="inline-flex items-center gap-2 px-2 text-sm text-gray-700">
          <input
            type="checkbox"
            checked={params.refund_needs_action === true}
            onChange={(e) => setParams((p) => ({ ...p, refund_needs_action: e.target.checked || undefined, page: 1 }))}
          />
          Refunds needing follow-up
        </label>
      </div>

      {manualRefund && selectedRefund?.admin && (
        <form
          className="card mb-5"
          aria-labelledby="manual-refund-heading"
          onSubmit={(event) => {
            event.preventDefault()
            const reference = refundReference.trim()
            if (!selectedRefund.admin || !reference || resolveRefundMutation.isPending) return
            resolveRefundMutation.mutate({ orderId: manualRefund.id, refundId: selectedRefund.admin.id, reference })
          }}
        >
          <h2 id="manual-refund-heading" className="font-semibold text-gray-900">
            Record manual refund for #{manualRefund.code}
          </h2>
          <p className="mt-1 text-sm text-gray-600">
            Send the full {formatRefundAmount(selectedRefund)} to the customer by another method before recording the transaction.
          </p>
          {selectedRefund.admin.provider_refund_id && (
            <p className="mt-1 text-sm text-gray-600">
              Failed Stripe refund <span className="font-mono">{selectedRefund.admin.provider_refund_id}</span>
            </p>
          )}
          <label htmlFor="refund-reference" className="mt-3 block text-sm font-medium">Refund transaction reference</label>
          <input
            id="refund-reference"
            className="input mt-1 max-w-lg"
            value={refundReference}
            onChange={(event) => setRefundReference(event.target.value)}
            maxLength={200}
            required
          />
          <div className="mt-3 flex gap-2">
            <button type="submit" className="btn-primary" disabled={!refundReference.trim() || resolveRefundMutation.isPending}>
              Save refund record
            </button>
            <button type="button" className="btn-secondary" disabled={resolveRefundMutation.isPending} onClick={() => setManualRefund(null)}>
              Close
            </button>
          </div>
        </form>
      )}

      {isLoading ? (
        <LoadingSpinner className="py-16" />
      ) : !data?.items?.length ? (
        <div className="bg-white rounded-xl border border-gray-100 p-12 text-center text-gray-500">
          <p className="font-medium">No orders found</p>
        </div>
      ) : (
        <div className="bg-white rounded-xl border border-gray-100 overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b border-gray-100 bg-gray-50">
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Order Code</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Customer</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Items</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Total</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Date</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Status</th>
                <th className="text-left px-4 py-3 font-semibold text-gray-600">Refund</th>
                <th className="text-right px-4 py-3 font-semibold text-gray-600">Actions</th>
              </tr>
            </thead>
            <tbody>
              {data.items.map((order) => (
                <tr
                  key={order.id}
                  className="border-b border-gray-50 hover:bg-gray-50 transition-colors"
                >
                  <td className="px-4 py-3">
                    <Link
                      to={`/orders/${order.id}`}
                      className="font-mono font-medium text-primary-600 hover:text-primary-700"
                    >
                      #{order.code}
                    </Link>
                  </td>
                  <td className="px-4 py-3 text-gray-600">
                    {order.user?.email || order.user_id || '—'}
                  </td>
                  <td className="px-4 py-3 text-gray-600">
                    {order.lines?.length || 0} items
                  </td>
                  <td className="px-4 py-3 font-semibold text-gray-900">
                    ${getOrderFinalPrice(order).toFixed(2)}
                  </td>
                  <td className="px-4 py-3 text-gray-500">
                    {new Date(order.created_at).toLocaleDateString()}
                  </td>
                  <td className="px-4 py-3">
                    <span className={`badge ${getOrderStatusColor(order.status)}`}>
                      {getOrderStatusLabel(order.status)}
                    </span>
                  </td>
                  <td className="px-4 py-3 text-gray-700">
                    {order.refund ? (
                      <>
                        <div>{REFUND_STATUS_LABELS[order.refund.status]}</div>
                        {order.refund.admin?.resolution_reference && (
                          <div className="max-w-52 break-all text-xs text-gray-500">{order.refund.admin.resolution_reference}</div>
                        )}
                        {order.refund.status === 'failed' && order.refund.admin && (
                          <button type="button" className="mt-1 text-sm font-medium text-primary-700 hover:underline" onClick={() => {
                            setManualRefund(order)
                            setRefundReference('')
                          }}>
                            Record manual refund
                          </button>
                        )}
                      </>
                    ) : '—'}
                  </td>
                  <td className="px-4 py-3 text-right">
                    <div className="relative inline-block">
                      <select
                        value={order.status}
                        onChange={(e) => handleStatusChange(order, e.target.value)}
                        disabled={updatingOrderId === order.id || (!isOrderCancellable(order.status) && order.status !== 'paid' && order.status !== 'in-progress')}
                        className="appearance-none bg-white border border-gray-200 rounded-lg px-3 py-1.5 text-sm pr-8 text-gray-700 cursor-pointer hover:border-primary-300 focus:outline-none focus:ring-1 focus:ring-primary-500 disabled:opacity-50"
                      >
                        <option value={order.status}>{getOrderStatusLabel(order.status)}</option>
                        {isOrderCancellable(order.status) && <option value="cancelled">{getOrderStatusLabel('cancelled')}</option>}
                        {order.status === 'paid' && <option value="in-progress">{getOrderStatusLabel('in-progress')}</option>}
                        {order.status === 'in-progress' && <option value="done">{getOrderStatusLabel('done')}</option>}
                      </select>
                      <ChevronDown className="absolute right-2 top-1/2 -translate-y-1/2 h-3.5 w-3.5 text-gray-400 pointer-events-none" />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>

          {data.pagination && (
            <div className="px-4 pb-4">
              <Pagination
                pagination={data.pagination}
                onPageChange={(page) => setParams((p) => ({ ...p, page }))}
              />
            </div>
          )}
        </div>
      )}
    </div>
  )
}
