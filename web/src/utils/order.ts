import type { Order, OrderRefund, OrderStatus } from '@/types'

export const REFUND_STATUS_LABELS: Record<OrderRefund['status'], string> = {
  pending: 'Refund in progress',
  succeeded: 'Refund sent',
  failed: 'Refund failed',
  resolved: 'Refund confirmed by support',
}

export function formatRefundAmount(refund: OrderRefund): string {
  return new Intl.NumberFormat('en-US', { style: 'currency', currency: refund.currency }).format(
    refund.amount / 100
  )
}

export const ORDER_STATUSES: readonly OrderStatus[] = [
  'new',
  'pending_payment',
  'paid',
  'in-progress',
  'done',
  'cancelled',
  'payment_failed',
]

export const ORDER_PROGRESS_STEPS: readonly OrderStatus[] = [
  'new',
  'pending_payment',
  'paid',
  'in-progress',
  'done',
]

export const CANCELLABLE_ORDER_STATUSES: readonly OrderStatus[] = [
  'new',
  'pending_payment',
  'payment_failed',
]

export const ORDER_STATUS_LABELS: Record<OrderStatus, string> = {
  new: 'New',
  pending_payment: 'Pending Payment',
  paid: 'Paid',
  'in-progress': 'In Progress',
  done: 'Done',
  cancelled: 'Cancelled',
  payment_failed: 'Payment Failed',
}

export const ORDER_STATUS_COLORS: Record<OrderStatus, string> = {
  new: 'badge-warning',
  pending_payment: 'badge-warning',
  paid: 'badge-info',
  'in-progress': 'badge-info',
  done: 'badge-success',
  cancelled: 'badge-danger',
  payment_failed: 'badge-danger',
}

export function getOrderStatusLabel(status: string): string {
  return ORDER_STATUS_LABELS[status as OrderStatus] ?? status
}

export function getOrderStatusColor(status: string): string {
  return ORDER_STATUS_COLORS[status as OrderStatus] ?? 'badge-default'
}

export function isOrderCancellable(status: string): boolean {
  return CANCELLABLE_ORDER_STATUSES.includes(status as OrderStatus)
}

export function getOrderFinalPrice(
  order: Pick<Order, 'total_price' | 'final_price' | 'discount_amount'>
): number {
  if (typeof order.final_price === 'number') {
    return order.final_price
  }
  if (typeof order.discount_amount === 'number') {
    return Math.max(0, (order.total_price ?? 0) - order.discount_amount)
  }
  return order.total_price ?? 0
}

export function getOrderDiscountAmount(
  order: Pick<Order, 'total_price' | 'final_price' | 'discount_amount'>
): number {
  if (typeof order.discount_amount === 'number') {
    return Math.max(0, order.discount_amount)
  }
  if (typeof order.final_price === 'number') {
    return Math.max(0, (order.total_price ?? 0) - order.final_price)
  }
  return 0
}

export function calculateCheckoutTotal(subtotal: number, discount = 0): number {
  return Math.max(0, subtotal - discount)
}
