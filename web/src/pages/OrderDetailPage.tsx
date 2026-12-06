import { ArrowLeft, MessageSquareWarning, Package, ShoppingCart } from 'lucide-react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { ordersApi } from '@/api/orders'
import { openAgentDrawer } from '@/components/AgentDrawer'
import LoadingSpinner from '@/components/LoadingSpinner'
import {
  ORDER_PROGRESS_STEPS,
  REFUND_STATUS_LABELS,
  formatRefundAmount,
  getOrderDiscountAmount,
  getOrderFinalPrice,
  getOrderStatusColor,
  getOrderStatusLabel,
  isOrderCancellable,
} from '@/utils/order'

export default function OrderDetailPage() {
  const { id } = useParams<{ id: string }>()
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const { data: order, isLoading } = useQuery({
    queryKey: ['order', id],
    queryFn: () => ordersApi.getOrder(id!),
    enabled: !!id,
    staleTime: 0,
    refetchInterval: (query) => {
      const refund = query.state.data?.refund
      return refund && refund.status !== 'resolved' ? 10_000 : false
    },
  })

  const cancelMutation = useMutation({
    mutationFn: () => ordersApi.cancelOrder(id!),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['order', id] })
      queryClient.invalidateQueries({ queryKey: ['orders'] })
      toast.success('Order cancelled')
    },
    onError: () => toast.error('Failed to cancel order'),
  })

  if (isLoading) return <LoadingSpinner className="min-h-[400px]" size="lg" />

  if (!order) {
    return (
      <div className="max-w-4xl mx-auto px-4 py-12 text-center">
        <p className="text-gray-500">Order not found</p>
        <button onClick={() => navigate('/orders')} className="btn-primary mt-4">
          Back to Orders
        </button>
      </div>
    )
  }

  const currentStep = ORDER_PROGRESS_STEPS.indexOf(order.status)
  const discountAmount = getOrderDiscountAmount(order)
  const finalPrice = getOrderFinalPrice(order)

  return (
    <div className="max-w-4xl mx-auto px-4 sm:px-6 lg:px-8 py-8">
      <Link
        to="/orders"
        className="inline-flex items-center gap-1.5 text-sm text-gray-500 hover:text-primary-600 mb-6 transition-colors"
      >
        <ArrowLeft className="h-4 w-4" />
        Back to Orders
      </Link>

      <div className="flex items-center justify-between mb-6">
        <div>
          <h1 className="text-2xl font-bold text-gray-900">Order #{order.code}</h1>
          <p className="text-sm text-gray-500 mt-0.5">
            Placed on{' '}
            {new Date(order.created_at).toLocaleDateString('en-US', {
              year: 'numeric',
              month: 'long',
              day: 'numeric',
            })}
          </p>
        </div>
        <span className={`badge text-sm ${getOrderStatusColor(order.status)}`}>
          {getOrderStatusLabel(order.status)}
        </span>
      </div>

      {order.refund && (
        <section className="card mb-5" aria-labelledby="refund-heading">
          <h2 id="refund-heading" className="font-semibold text-gray-900">Refund</h2>
          <p role="status" className="mt-1 text-sm text-gray-700">
            {REFUND_STATUS_LABELS[order.refund.status]} · {formatRefundAmount(order.refund)}
          </p>
          {order.refund.status === 'failed' && (
            <p className="mt-1 text-sm text-gray-600">
              The refund could not be sent. Contact support to arrange another way to receive it.
            </p>
          )}
        </section>
      )}

      {/* Progress Steps */}
      {order.status !== 'cancelled' && order.status !== 'payment_failed' && (
        <div className="card mb-5">
          <div className="flex items-center justify-between">
            {ORDER_PROGRESS_STEPS.map((step, idx) => (
              <div key={step} className="flex items-center flex-1">
                <div className="flex flex-col items-center">
                  <div
                    className={`h-8 w-8 rounded-full flex items-center justify-center text-xs font-bold transition-colors ${
                      idx <= currentStep
                        ? 'bg-primary-600 text-white'
                        : 'bg-gray-100 text-gray-400'
                    }`}
                  >
                    {idx < currentStep ? '✓' : idx + 1}
                  </div>
                  <span className="text-xs text-gray-500 mt-1">
                    {getOrderStatusLabel(step)}
                  </span>
                </div>
                {idx < ORDER_PROGRESS_STEPS.length - 1 && (
                  <div
                    className={`flex-1 h-0.5 mx-2 ${
                      idx < currentStep ? 'bg-primary-600' : 'bg-gray-200'
                    }`}
                  />
                )}
              </div>
            ))}
          </div>
        </div>
      )}

      <div className="grid grid-cols-1 lg:grid-cols-3 gap-5">
        <div className="lg:col-span-2 space-y-5">
          {/* Order Items */}
          <div className="card">
            <h2 className="font-bold text-gray-900 mb-4">Order Items</h2>
            <div className="space-y-3">
              {order.lines?.map((line, idx) => {
                const productId = line.product_id ?? line.product?.id
                const lineKey = line.id ?? line.product?.id ?? idx
                const lineTotal = line.price ?? (line.product?.price ?? 0) * line.quantity

                return (
                  <div
                    key={lineKey}
                    className="flex items-center gap-3 py-2 border-b border-gray-50 last:border-0"
                  >
                    <div className="h-14 w-14 bg-gray-100 rounded-lg flex-shrink-0 flex items-center justify-center">
                      <ShoppingCart className="h-6 w-6 text-gray-300" />
                    </div>
                    <div className="flex-1 min-w-0">
                      {productId ? (
                        <Link
                          to={`/products/${productId}`}
                          className="text-sm font-medium text-gray-900 hover:text-primary-600 line-clamp-1"
                        >
                          {line.product?.name ?? 'Product'}
                        </Link>
                      ) : (
                        <span className="text-sm font-medium text-gray-900 line-clamp-1">
                          {line.product?.name ?? 'Product'}
                        </span>
                      )}
                      <p className="text-xs text-gray-500">Qty: {line.quantity}</p>
                    </div>
                    <p className="font-semibold text-sm text-gray-900">
                      ${lineTotal.toFixed(2)}
                    </p>
                  </div>
                )
              })}
            </div>
          </div>
        </div>

        <div className="space-y-5">
          {/* Summary */}
          <div className="card">
            <h2 className="font-bold text-gray-900 mb-4">Summary</h2>
            <div className="space-y-2 text-sm">
              <div className="flex justify-between text-gray-600">
                <span>Subtotal</span>
                <span>${(order.total_price ?? 0).toFixed(2)}</span>
              </div>
              {(order.coupon_code || discountAmount > 0) && (
                <div className="flex justify-between text-green-600">
                  <span>
                    {order.coupon_code ? `Coupon: ${order.coupon_code}` : 'Discount'}
                  </span>
                  <span>
                    {discountAmount > 0 ? `-$${discountAmount.toFixed(2)}` : 'Applied'}
                  </span>
                </div>
              )}
              <div className="border-t border-gray-100 pt-2 flex justify-between font-bold text-gray-900">
                <span>Total</span>
                <span>${finalPrice.toFixed(2)}</span>
              </div>
            </div>
          </div>

          {(order.shipping_address || order.note) && (
            <div className="card space-y-3 text-sm text-gray-700">
              {order.shipping_address && (
                <div>
                  <h2 className="font-bold text-gray-900">Delivery Address</h2>
                  <p className="mt-1 whitespace-pre-line break-words">{order.shipping_address}</p>
                </div>
              )}
              {order.note && (
                <div>
                  <h2 className="font-bold text-gray-900">Order Note</h2>
                  <p className="mt-1 whitespace-pre-line break-words">{order.note}</p>
                </div>
              )}
            </div>
          )}

          {/* Actions */}
          {(isOrderCancellable(order.status) ||
            order.status === 'paid' ||
            order.status === 'in-progress' ||
            order.status === 'done') && (
            <div className="card space-y-2.5">
              <h2 className="font-bold text-gray-900 mb-3">Actions</h2>
              {(order.status === 'pending_payment' || order.status === 'payment_failed') && (
                <Link to={`/checkout/payment/${order.id}`} className="btn-primary w-full justify-center">
                  {order.status === 'payment_failed' ? 'Retry Payment' : 'Continue to Payment'}
                </Link>
              )}
              {isOrderCancellable(order.status) && (
                <button
                  onClick={() => cancelMutation.mutate()}
                  disabled={cancelMutation.isPending}
                  className="btn-danger w-full"
                >
                  <Package className="h-4 w-4" />
                  {cancelMutation.isPending ? 'Cancelling...' : 'Cancel Order'}
                </button>
              )}
              {(order.status === 'paid' ||
                order.status === 'in-progress' ||
                order.status === 'done') && (
                <button
                  type="button"
                  onClick={() =>
                    openAgentDrawer({
                      scene: 'post_purchase',
                      activeOrderId: order.id,
                      initialPrompt: `我要针对订单 #${order.code} (ID: ${order.id}) 申请退单或价保补偿，请帮我核对并提交审批。`,
                    })
                  }
                  className="w-full inline-flex items-center justify-center gap-2 rounded-lg border border-primary-200 bg-primary-50 px-4 py-2.5 text-sm font-medium text-primary-700 hover:bg-primary-100 transition-colors"
                >
                  <MessageSquareWarning className="h-4 w-4" />
                  <span>Request Refund / Price Protection（申请退单/价保补偿）</span>
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
