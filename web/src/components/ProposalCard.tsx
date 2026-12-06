import { useEffect, useState } from 'react'
import {
  AlertTriangle,
  CheckCircle2,
  Clock,
  ShieldAlert,
  ShoppingBag,
  Tag,
  Truck,
  XCircle,
} from 'lucide-react'
import {
  InsufficientStockConflictError,
  ProposalQuoteChangedError,
  confirmAgentProposal,
  rejectAgentProposal,
} from '@/api/agent'
import type {
  AgentActionProposal,
  ConfirmProposalResponse,
  IssueCompCouponPayload,
  PlaceOrderPayload,
  RefundPaidOrderPayload,
} from '@/types'

export interface ProposalCardProps {
  proposal: AgentActionProposal
  onConfirmed?: (response: ConfirmProposalResponse) => void
  onRejected?: (proposal: AgentActionProposal) => void
  onReplaced?: (oldProposalId: string, nextProposal: AgentActionProposal) => void
}

function formatMoney(value: unknown): string {
  const num = typeof value === 'number' ? value : Number(value ?? 0)
  return Number.isFinite(num) ? `$${num.toFixed(2)}` : '$0.00'
}

export default function ProposalCard({
  proposal,
  onConfirmed,
  onRejected,
  onReplaced,
}: ProposalCardProps) {
  const [currentProposal, setCurrentProposal] =
    useState<AgentActionProposal>(proposal)
  const [isSubmitting, setIsSubmitting] = useState(false)
  const [substitutionNotice, setSubstitutionNotice] = useState<string | null>(
    null
  )
  const [errorMessage, setErrorMessage] = useState<string | null>(null)
  const [confirmedOrderCode, setConfirmedOrderCode] = useState<string | null>(
    null
  )

  useEffect(() => {
    setCurrentProposal(proposal)
  }, [proposal])

  const isCustomerPlaceOrder =
    currentProposal.action_type === 'place_order' &&
    currentProposal.required_role === 'customer'
  const isAdminOnlyProposal =
    currentProposal.required_role === 'admin' ||
    currentProposal.action_type === 'refund_paid_order' ||
    currentProposal.action_type === 'issue_compensation_coupon'

  const handleConfirmOrder = async () => {
    if (!isCustomerPlaceOrder || isSubmitting) return
    setIsSubmitting(true)
    setErrorMessage(null)

    const previousId = currentProposal.id
    try {
      const res = await confirmAgentProposal(
        currentProposal.id,
        `confirm:${currentProposal.id}`
      )
      setCurrentProposal(res.proposal)
      setSubstitutionNotice(null)
      if (res.order?.code) {
        setConfirmedOrderCode(res.order.code)
      }
      onConfirmed?.(res)
    } catch (err) {
      if (err instanceof InsufficientStockConflictError) {
        if (err.replanProposal) {
          const reasonParts = [
            err.message,
            err.replanSolution?.savings_reason,
          ].filter(Boolean)
          setSubstitutionNotice(
            reasonParts.join(' — ') ||
              'Original item ran out of stock; switched to an in-stock substitute.'
          )
          setCurrentProposal(err.replanProposal)
          onReplaced?.(previousId, err.replanProposal)
        } else {
          setCurrentProposal((previous) => ({ ...previous, status: 'conflicted' }))
          setErrorMessage(err.replanError || err.message)
        }
      } else if (err instanceof ProposalQuoteChangedError) {
        setCurrentProposal((previous) => ({ ...previous, status: 'conflicted' }))
        setErrorMessage(err.message)
      } else if (err instanceof Error) {
        setErrorMessage(err.message)
      } else {
        setErrorMessage('Failed to confirm proposal.')
      }
    } finally {
      setIsSubmitting(false)
    }
  }

  const handleRejectOrder = async () => {
    if (!isCustomerPlaceOrder || isSubmitting) return
    setIsSubmitting(true)
    setErrorMessage(null)
    try {
      const updated = await rejectAgentProposal(
        currentProposal.id,
        'Cancelled by customer'
      )
      setCurrentProposal(updated)
      setSubstitutionNotice(null)
      onRejected?.(updated)
    } catch (err) {
      setErrorMessage(
        err instanceof Error ? err.message : 'Failed to cancel proposal.'
      )
    } finally {
      setIsSubmitting(false)
    }
  }

  const dryRun = currentProposal.dry_run_result_json || {}
  const statusBadge = (() => {
    switch (currentProposal.status) {
      case 'executed':
        return {
          label: 'Executed / 已执行',
          className: 'bg-green-100 text-green-800 border-green-200',
          Icon: CheckCircle2,
        }
      case 'rejected':
        return {
          label: 'Cancelled / 已取消',
          className: 'bg-gray-100 text-gray-700 border-gray-200',
          Icon: XCircle,
        }
      case 'expired':
        return {
          label: 'Expired / 已过期',
          className: 'bg-amber-100 text-amber-800 border-amber-200',
          Icon: Clock,
        }
      case 'conflicted':
        return {
          label: 'Conflicted / 库存或状态冲突',
          className: 'bg-red-100 text-red-800 border-red-200',
          Icon: AlertTriangle,
        }
      default:
        return isAdminOnlyProposal
          ? {
              label: 'Submitted for Merchant Approval / 等待商家后台审批',
              className: 'bg-amber-50 text-amber-800 border-amber-200',
              Icon: ShieldAlert,
            }
          : {
              label: 'Pending Confirmation / 待确认下单',
              className: 'bg-primary-50 text-primary-700 border-primary-200',
              Icon: ShoppingBag,
            }
    }
  })()

  const StatusIcon = statusBadge.Icon

  if (isAdminOnlyProposal) {
    const isRefund = currentProposal.action_type === 'refund_paid_order'
    const refundPayload = currentProposal.payload_json as Partial<RefundPaidOrderPayload>
    const couponPayload = currentProposal.payload_json as Partial<IssueCompCouponPayload>
    const orderDisplay =
      refundPayload.order_code ||
      couponPayload.order_code ||
      currentProposal.order_id ||
      refundPayload.order_id ||
      couponPayload.order_id ||
      '-'

    return (
      <div
        data-testid={`proposal-card-${currentProposal.id}`}
        className="rounded-xl border border-amber-200 bg-white p-4 shadow-sm space-y-3"
      >
        <div className="flex items-start justify-between gap-2">
          <div>
            <p className="text-xs font-semibold uppercase tracking-wide text-amber-700">
              {isRefund
                ? 'Refund Request / 退单退款申请'
                : 'Compensation Coupon / 价保补偿券申请'}
            </p>
            <p className="text-xs text-gray-500 mt-0.5">Order: {orderDisplay}</p>
          </div>
          <span
            data-testid="admin-approval-badge"
            className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-xs font-medium ${statusBadge.className}`}
          >
            <StatusIcon className="h-3.5 w-3.5" />
            {statusBadge.label}
          </span>
        </div>

        <div className="rounded-lg bg-amber-50/60 p-3 text-xs text-gray-700 space-y-1.5">
          {isRefund ? (
            <div className="flex justify-between">
              <span className="text-gray-500">Estimated Refund / 试算退款额</span>
              <span className="font-semibold text-gray-900">
                {formatMoney(
                  refundPayload.refund_amount ?? dryRun.refund_amount
                )}
              </span>
            </div>
          ) : (
            <>
              <div className="flex justify-between">
                <span className="text-gray-500">Coupon Value / 补偿券面额</span>
                <span className="font-semibold text-gray-900">
                  {couponPayload.discount_type === 'percentage'
                    ? `${couponPayload.discount_value ?? 0}%`
                    : formatMoney(couponPayload.discount_value)}
                </span>
              </div>
              {couponPayload.min_order_amount !== undefined && (
                <div className="flex justify-between">
                  <span className="text-gray-500">Min Order / 门槛金额</span>
                  <span>{formatMoney(couponPayload.min_order_amount)}</span>
                </div>
              )}
            </>
          )}
          {(refundPayload.reason || couponPayload.reason) && (
            <p className="text-gray-600 pt-1 border-t border-amber-100">
              Reason: {refundPayload.reason || couponPayload.reason}
            </p>
          )}
          {couponPayload.external_source && (
            <p className="text-gray-500">
              Price Reference: {couponPayload.external_source} (
              {formatMoney(couponPayload.external_price)})
            </p>
          )}
        </div>
      </div>
    )
  }

  // Customer place_order proposal
  const placeOrderPayload =
    currentProposal.payload_json as Partial<PlaceOrderPayload>
  const dryRunLines = Array.isArray(dryRun.lines) ? dryRun.lines : []
  const payloadLines = Array.isArray(placeOrderPayload.lines)
    ? placeOrderPayload.lines
    : []

  const rawLines = dryRunLines.length > 0 ? dryRunLines : payloadLines
  const displayLines = rawLines.map((line) => {
    const productName =
      ('product_name' in line && line.product_name) ||
      ('name' in line && line.name) ||
      line.product_id
    const unitPrice = line.unit_price ?? 0
    const lineTotal =
      'line_total' in line && typeof line.line_total === 'number'
        ? line.line_total
        : unitPrice * line.quantity
    return {
      key: line.product_id,
      name: productName,
      quantity: line.quantity,
      unitPrice,
      lineTotal,
    }
  })

  const couponCode =
    (typeof dryRun.coupon_code === 'string' && dryRun.coupon_code) ||
    placeOrderPayload.coupon_code ||
    ''
  const totalPrice =
    typeof dryRun.total_price === 'number'
      ? dryRun.total_price
      : displayLines.reduce((sum, l) => sum + l.lineTotal, 0)
  const discountAmount =
    typeof dryRun.discount_amount === 'number' ? dryRun.discount_amount : 0
  const finalPrice =
    typeof dryRun.final_price === 'number'
      ? dryRun.final_price
      : Math.max(0, totalPrice - discountAmount)

  return (
    <div
      data-testid={`proposal-card-${currentProposal.id}`}
      className="rounded-xl border border-gray-200 bg-white p-4 shadow-sm space-y-3"
    >
      <div className="flex items-start justify-between gap-2">
        <div>
          <p className="text-xs font-semibold uppercase tracking-wide text-primary-700">
            Order Proposal / 智能凑单提案
          </p>
          <p className="text-[11px] text-gray-400">ID: {currentProposal.id}</p>
        </div>
        <span
          className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 text-xs font-medium ${statusBadge.className}`}
        >
          <StatusIcon className="h-3.5 w-3.5" />
          {statusBadge.label}
        </span>
      </div>

      {substitutionNotice && (
        <div
          data-testid="replan-substitution-banner"
          role="alert"
          className="rounded-lg border border-amber-300 bg-amber-50 p-3 text-xs text-amber-900 flex items-start gap-2"
        >
          <AlertTriangle className="h-4 w-4 text-amber-600 flex-shrink-0 mt-0.5" />
          <div>
            <p className="font-semibold">
              Stock Substitution Applied / 已自动切换为平替方案
            </p>
            <p className="mt-0.5 text-amber-800">{substitutionNotice}</p>
          </div>
        </div>
      )}

      {errorMessage && (
        <div
          data-testid="proposal-error-banner"
          role="alert"
          className="rounded-lg border border-red-200 bg-red-50 p-3 text-xs text-red-700 flex items-start gap-2"
        >
          <AlertTriangle className="h-4 w-4 flex-shrink-0 mt-0.5" />
          <span>{errorMessage}</span>
        </div>
      )}

      {confirmedOrderCode && (
        <div className="rounded-lg border border-green-200 bg-green-50 p-2.5 text-xs text-green-800">
          Order created: <span className="font-semibold">#{confirmedOrderCode}</span>
        </div>
      )}

      <div className="divide-y divide-gray-100 rounded-lg border border-gray-100 bg-gray-50/50 px-3">
        {displayLines.map((line) => (
          <div
            key={line.key}
            className="flex items-center justify-between py-2 text-xs"
          >
            <div className="min-w-0 pr-2">
              <p className="font-medium text-gray-900 truncate">{line.name}</p>
              <p className="text-gray-500">
                Qty {line.quantity} × {formatMoney(line.unitPrice)}
              </p>
            </div>
            <span className="font-semibold text-gray-900">
              {formatMoney(line.lineTotal)}
            </span>
          </div>
        ))}
      </div>

      <div className="space-y-1 text-xs text-gray-600 pt-1">
        <div className="flex justify-between">
          <span>Original Price / 原价</span>
          <span>{formatMoney(totalPrice)}</span>
        </div>
        {couponCode && (
          <div className="flex justify-between text-green-700">
            <span className="inline-flex items-center gap-1">
              <Tag className="h-3.5 w-3.5" />
              Coupon ({couponCode})
            </span>
            <span>-{formatMoney(discountAmount)}</span>
          </div>
        )}
        <div className="flex justify-between text-emerald-700">
          <span className="inline-flex items-center gap-1">
            <Truck className="h-3.5 w-3.5" />
            Shipping / 运费
          </span>
          <span className="font-medium">Free Shipping (免邮)</span>
        </div>
        <div className="flex justify-between border-t border-gray-100 pt-1.5 text-sm font-bold text-gray-900">
          <span>Final Price / 实付</span>
          <span>{formatMoney(finalPrice)}</span>
        </div>
      </div>

      {currentProposal.status === 'pending_approval' && isCustomerPlaceOrder && (
        <div className="flex items-center gap-2 pt-1">
          <button
            type="button"
            onClick={handleConfirmOrder}
            disabled={isSubmitting}
            className="flex-1 rounded-lg bg-primary-600 px-3 py-2 text-xs font-semibold text-white hover:bg-primary-700 disabled:opacity-50 transition-colors"
          >
            {isSubmitting ? 'Confirming...' : 'Confirm Order'}
          </button>
          <button
            type="button"
            onClick={handleRejectOrder}
            disabled={isSubmitting}
            className="rounded-lg border border-gray-300 bg-white px-3 py-2 text-xs font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-50 transition-colors"
          >
            Cancel
          </button>
        </div>
      )}
    </div>
  )
}
