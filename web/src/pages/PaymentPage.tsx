import { useEffect, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { Clock, CreditCard, Loader2 } from 'lucide-react'

import { paymentsApi } from '@/api/payments'
import { ordersApi } from '@/api/orders'
import LoadingSpinner from '@/components/LoadingSpinner'
import type { Order } from '@/types'

// PaymentPage hosts the Stripe PaymentElement after an order has been placed but before
// payment clears. We deliberately delay loading @stripe/stripe-js until the publishable key
// is fetched so the bundle stays small for users who never reach checkout.

interface StripeLike {
  elements(opts: { clientSecret: string; appearance?: object }): StripeElementsLike
  confirmPayment(args: {
    elements: StripeElementsLike
    confirmParams: { return_url: string }
    redirect?: 'if_required'
  }): Promise<{ error?: { message?: string }; paymentIntent?: { status: string } }>
}

interface StripeElementsLike {
  create(type: string): { mount(selector: string): void; destroy(): void }
  submit(): Promise<{ error?: { message?: string } }>
}

declare global {
  interface Window {
    Stripe?: (key: string) => StripeLike
  }
}

async function loadStripeJS(): Promise<void> {
  if (window.Stripe) return
  await new Promise<void>((resolve, reject) => {
    const s = document.createElement('script')
    s.src = 'https://js.stripe.com/v3/'
    s.onload = () => resolve()
    s.onerror = () => reject(new Error('failed to load Stripe.js'))
    document.head.appendChild(s)
  })
}

export default function PaymentPage() {
  const { orderId } = useParams<{ orderId: string }>()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [stripe, setStripe] = useState<StripeLike | null>(null)
  const [elements, setElements] = useState<StripeElementsLike | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const [awaitingWebhook, setAwaitingWebhook] = useState(false)
  const [webhookWaitStart, setWebhookWaitStart] = useState<number | null>(null)

  const { data: cfg } = useQuery({
    queryKey: ['publicConfig'],
    queryFn: paymentsApi.publicConfig,
  })

  // Poll until payment is confirmed or the order is cancelled.
  const { data: order } = useQuery({
    queryKey: ['order', orderId],
    queryFn: () => ordersApi.getOrder(orderId!),
    enabled: !!orderId,
    refetchInterval: (query) => {
      const status = query.state.data?.status
      return status === 'paid' || status === 'cancelled' ? false : 3000
    },
  })
  const orderCancelled = order?.status === 'cancelled'

  const { data: intent, isLoading: intentLoading, error: intentError } = useQuery({
    queryKey: ['payment-intent', orderId],
    queryFn: () => paymentsApi.createIntent(orderId!),
    enabled: !!orderId && !orderCancelled,
  })

  // Reservation TTL is 15 minutes from order creation. We approximate from order.created_at;
  // when expired, the sweeper will cancel server-side, but we surface the deadline immediately
  // so the customer knows why the payment form may stop accepting input.
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (orderCancelled) return
    const t = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(t)
  }, [orderCancelled])

  useEffect(() => {
    if (orderCancelled || !cfg?.stripe_publishable_key || !intent?.client_secret) return
    let disposed = false
    let paymentElement: ReturnType<StripeElementsLike['create']> | undefined
    ;(async () => {
      try {
        await loadStripeJS()
        if (disposed || !window.Stripe) return
        const s = window.Stripe(cfg.stripe_publishable_key)
        const els = s.elements({ clientSecret: intent.client_secret })
        paymentElement = els.create('payment')
        paymentElement.mount('#payment-element')
        setStripe(s)
        setElements(els)
      } catch (e) {
        if (!disposed) toast.error((e as Error).message)
      }
    })()
    return () => {
      disposed = true
      paymentElement?.destroy()
    }
  }, [cfg?.stripe_publishable_key, intent?.client_secret, orderCancelled])

  useEffect(() => {
    if (order?.status === 'paid') {
      toast.success('Payment confirmed')
      // Drop any stale list cache so the orders page reflects the new paid order on next mount.
      queryClient.invalidateQueries({ queryKey: ['orders'] })
      navigate(`/orders/${orderId}`, { replace: true })
    } else if (order?.status === 'payment_failed' || order?.status === 'cancelled') {
      setAwaitingWebhook(false)
      setWebhookWaitStart(null)
    }
  }, [order?.status, orderId, navigate, queryClient])

  const handlePay = async () => {
    // The order can be cancelled while Stripe is validating or confirming the form.
    const isCancelled = () => queryClient.getQueryData<Order>(['order', orderId])?.status === 'cancelled'
    if (!stripe || !elements || isCancelled()) return
    setSubmitting(true)
    try {
      const submitResult = await elements.submit()
      if (isCancelled()) return
      if (submitResult.error) {
        toast.error(submitResult.error.message || 'payment input invalid')
        return
      }
      const result = await stripe.confirmPayment({
        elements,
        confirmParams: { return_url: window.location.origin + `/orders/${orderId}` },
        redirect: 'if_required',
      })
      if (isCancelled()) return
      if (result.error) {
        toast.error(result.error.message || 'payment failed')
        return
      }
      // PaymentIntent typically returns "succeeded" or "processing"; webhook confirms server-side.
      toast.success('Payment submitted, waiting for confirmation…')
      setAwaitingWebhook(true)
      setWebhookWaitStart(Date.now())
    } catch (error) {
      if (!isCancelled()) toast.error(error instanceof Error ? error.message : 'payment failed')
    } finally {
      setSubmitting(false)
    }
  }

  // If we've been waiting on the webhook for too long, the most common cause locally is
  // that `stripe listen --forward-to localhost:8888/api/v1/webhooks/stripe` isn't running.
  const webhookSlow =
    awaitingWebhook && webhookWaitStart !== null && now - webhookWaitStart > 20_000

  if (orderCancelled) {
    return (
      <div className="mx-auto max-w-2xl px-4 py-12">
        <h1 className="text-2xl font-bold text-gray-900">Order cancelled</h1>
        <Link to={`/orders/${orderId}`} className="btn-secondary mt-4 inline-flex">View order</Link>
      </div>
    )
  }

  if (intentLoading) return <LoadingSpinner className="min-h-[400px]" size="lg" />

  if (intentError) {
    const apiError = (intentError as { response?: { data?: { error?: { message?: string } } } }).response?.data?.error
    return (
      <div className="mx-auto max-w-2xl px-4 py-12">
        <p role="alert">{apiError?.message ?? 'Could not start payment. Try opening the order again.'}</p>
        <Link to={`/orders/${orderId}`} className="btn-secondary mt-4 inline-flex">View order</Link>
      </div>
    )
  }

  const deadlineMs = order?.created_at
    ? new Date(order.created_at).getTime() + 15 * 60 * 1000
    : null
  const remainingMs = deadlineMs ? deadlineMs - now : null
  const expired = remainingMs !== null && remainingMs <= 0
  const warning = remainingMs !== null && remainingMs > 0 && remainingMs < 2 * 60 * 1000

  let timerLabel = 'Reserved for 15 minutes'
  if (remainingMs !== null) {
    if (expired) {
      timerLabel = 'Reservation expired — order will be cancelled shortly'
    } else {
      const m = Math.floor(remainingMs / 60000)
      const s = Math.floor((remainingMs % 60000) / 1000)
      timerLabel = `Reserved for ${m}:${String(s).padStart(2, '0')}`
    }
  }
  const timerStyle = expired
    ? 'bg-red-50 border-red-200 text-red-700'
    : warning
      ? 'bg-amber-50 border-amber-200 text-amber-700'
      : 'bg-primary-50 border-primary-200 text-primary-700'

  return (
    <div className="max-w-2xl mx-auto px-4 sm:px-6 lg:px-8 py-8">
      <h1 className="text-2xl font-bold text-gray-900 mb-2 flex items-center gap-2">
        <CreditCard className="h-6 w-6 text-primary-600" />
        Complete Payment
      </h1>
      <p className="text-sm text-gray-500 mb-4">Order #{orderId}</p>

      <div className={`flex items-center gap-2 border rounded-lg px-4 py-3 mb-6 text-sm font-medium ${timerStyle}`}>
        <Clock className="h-4 w-4" />
        <span>{timerLabel}</span>
      </div>

      <div className="card">
        <div id="payment-element" className="min-h-[200px]" />
        <button
          onClick={handlePay}
          disabled={!stripe || submitting || awaitingWebhook || expired || order?.status === 'paid'}
          className="btn-primary w-full mt-6 py-3"
        >
          {submitting ? (
            <>
              <Loader2 className="h-4 w-4 animate-spin" />
              Processing…
            </>
          ) : awaitingWebhook ? (
            <>
              <Loader2 className="h-4 w-4 animate-spin" />
              Waiting for confirmation…
            </>
          ) : (
            <>Pay ${((intent?.amount ?? 0) / 100).toFixed(2)}</>
          )}
        </button>
      </div>

      {webhookSlow && order?.status !== 'paid' && (
        <p className="mt-4 text-sm text-amber-700">
          Still waiting for Stripe to confirm the payment. In local dev, make sure
          <code className="mx-1 px-1 py-0.5 bg-amber-100 rounded">stripe listen --forward-to localhost:8888/api/v1/webhooks/stripe</code>
          is running so webhooks reach the backend.
        </p>
      )}

      {order?.status === 'payment_failed' && !expired && (
        <p className="mt-4 text-sm text-red-600">
          Payment failed. You can try again before the reservation expires.
        </p>
      )}
    </div>
  )
}
