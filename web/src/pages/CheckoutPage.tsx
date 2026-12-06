import { CheckCircle, MapPin, Plus, Tag, X } from 'lucide-react'
import { useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import { useCart } from '@/hooks/useCart'
import { ordersApi } from '@/api/orders'
import { addressesApi } from '@/api/addresses'
import { couponsApi } from '@/api/coupons'
import LoadingSpinner from '@/components/LoadingSpinner'
import { calculateCheckoutTotal } from '@/utils/order'
import type { Address, Coupon, CreateOrderRequest } from '@/types'

type CheckoutError = {
  code?: string
  message?: string
  details?: { product_id?: string; requested?: number }
}

export default function CheckoutPage() {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [selectedAddressId, setSelectedAddressId] = useState<string | null>(null)
  const [couponCode, setCouponCode] = useState('')
  const [appliedCoupon, setAppliedCoupon] = useState<Coupon | null>(null)
  const [couponError, setCouponError] = useState('')
  const [showAddAddress, setShowAddAddress] = useState(false)
  const [stockConflict, setStockConflict] = useState<{ productId: string; requested: number; message: string } | null>(null)
  const [newAddress, setNewAddress] = useState({
    name: '', phone: '', street: '', city: '', country: '',
  })

  const { cart, store: cartStore } = useCart()
  const cartLoading = false

  const { data: addresses, isLoading: addressLoading } = useQuery({
    queryKey: ['addresses'],
    queryFn: addressesApi.getAddresses,
  })

  const createAddressMutation = useMutation({
    mutationFn: addressesApi.createAddress,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['addresses'] })
      setShowAddAddress(false)
      setNewAddress({ name: '', phone: '', street: '', city: '', country: '' })
      toast.success('Address added!')
    },
    onError: () => toast.error('Failed to add address'),
  })

  const placeOrderMutation = useMutation({
    mutationFn: ({ data, attempt }: { data: CreateOrderRequest; attempt: string }) => {
      const storedKey = sessionStorage.getItem(attempt)
      const checkoutKey = storedKey ?? Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
      if (!storedKey) sessionStorage.setItem(attempt, checkoutKey)
      return ordersApi.createOrder(data, checkoutKey)
    },
    onSuccess: (order, { attempt }) => {
      sessionStorage.removeItem(attempt)
      cartStore.clear()
      queryClient.invalidateQueries({ queryKey: ['orders'] })
      const payable = order.status === 'pending_payment' || order.status === 'payment_failed'
      toast.success(payable ? 'Order placed — finish payment to confirm' : 'Order found')
      navigate(payable ? `/checkout/payment/${order.id}` : `/orders/${order.id}`)
    },
    onError: (err: unknown) => {
      const { response } = err as { response?: { status?: number; data?: { error?: CheckoutError; result?: { error?: CheckoutError } } } }
      const apiError = response?.data?.error ?? response?.data?.result?.error
      if (response?.status === 409 && apiError?.code === 'INSUFFICIENT_STOCK') {
        setStockConflict({
          productId: apiError.details?.product_id ?? '',
          requested: apiError.details?.requested ?? 0,
          message: apiError.message ?? 'Some items are no longer available in the requested quantity.',
        })
        return
      }
      if (apiError?.code === 'PAYMENT_AMOUNT_TOO_LOW' || apiError?.code === 'ORDER_IDEMPOTENCY_CONFLICT') {
        toast.error(apiError.message ?? 'Review the checkout details and try again')
        return
      }
      toast.error('Failed to place order')
    },
  })

  const applyCoupon = async () => {
    if (!couponCode.trim()) return
    setCouponError('')
    try {
      const coupon = await couponsApi.getCoupon(couponCode.trim())
      setAppliedCoupon(coupon)
      toast.success(`Coupon "${coupon.code}" applied!`)
    } catch {
      setCouponError('Invalid or expired coupon code')
      setAppliedCoupon(null)
    }
  }

  const lines = cart.items
  const subtotal = lines.reduce(
    (sum, line) => sum + (line.snapshot?.price || 0) * line.quantity,
    0,
  )

  const discount = appliedCoupon
    ? appliedCoupon.discount_type === 'percentage'
      ? subtotal * (appliedCoupon.discount_value / 100)
      : appliedCoupon.discount_value
    : 0

  const total = calculateCheckoutTotal(subtotal, discount)
  const currentAddress = addresses?.find((addr) => addr.id === selectedAddressId)
    ?? addresses?.find((addr) => addr.is_default)
    ?? (addresses?.length === 1 ? addresses[0] : undefined)

  const handlePlaceOrder = () => {
    if (lines.length === 0) {
      toast.error('Your cart is empty')
      return
    }
    if (!currentAddress) {
      toast.error('Choose a delivery address')
      return
    }
    const data: CreateOrderRequest = {
      coupon_code: appliedCoupon?.code,
      shipping_address: [
        [currentAddress.name, currentAddress.phone].filter(Boolean).join(', '),
        [currentAddress.street, currentAddress.city, currentAddress.country].filter(Boolean).join(', '),
      ].join('\n'),
      lines: lines.map((l) => ({
        product_id: l.product_id,
        quantity: l.quantity,
      })),
    }
    const items = data.lines.map(line => [line.product_id, line.quantity] as const)
      .sort(([aId, aQuantity], [bId, bQuantity]) => aId.localeCompare(bId) || aQuantity - bQuantity)
    const attempt = 'goshop:checkout:' + JSON.stringify([
      currentAddress.user_id, currentAddress.id, currentAddress.updated_at, data.coupon_code, items,
    ])
    placeOrderMutation.mutate({ data, attempt })
  }

  if (cartLoading || addressLoading) {
    return <LoadingSpinner className="min-h-[400px]" size="lg" />
  }

  return (
    <div className="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8 py-8">
      <h1 className="text-2xl font-bold text-gray-900 mb-6">Checkout</h1>

      <div className="grid grid-cols-1 lg:grid-cols-3 gap-6">
        <div className="lg:col-span-2 space-y-5">
          {/* Address Selection */}
          <div className="card">
            <h2 className="font-bold text-gray-900 mb-4 flex items-center gap-2">
              <MapPin className="h-5 w-5 text-primary-600" />
              Delivery Address
            </h2>

            {addresses && addresses.length > 0 ? (
              <div className="space-y-2 mb-4">
                {addresses.map((addr: Address) => (
                  <label
                    key={addr.id}
                    className={`flex items-start gap-3 p-3 rounded-xl border cursor-pointer transition-colors ${
                      currentAddress?.id === addr.id
                        ? 'border-primary-500 bg-primary-50'
                        : 'border-gray-200 hover:border-gray-300'
                    }`}
                  >
                    <input
                      type="radio"
                      name="address"
                      value={addr.id}
                      checked={currentAddress?.id === addr.id}
                      onChange={() => setSelectedAddressId(addr.id)}
                      className="mt-0.5 text-primary-600"
                    />
                    <div>
                      <p className="font-medium text-sm text-gray-900">
                        {addr.name}
                        {addr.is_default && (
                          <span className="ml-2 badge badge-info">Default</span>
                        )}
                      </p>
                      <p className="text-sm text-gray-500">{addr.phone}</p>
                      <p className="text-sm text-gray-500">
                        {addr.street}, {addr.city}, {addr.country}
                      </p>
                    </div>
                  </label>
                ))}
              </div>
            ) : (
              <p className="text-sm text-gray-500 mb-3">No addresses saved. Add one below.</p>
            )}

            <button
              onClick={() => setShowAddAddress(!showAddAddress)}
              className="flex items-center gap-1 text-sm text-primary-600 hover:text-primary-700 font-medium"
            >
              <Plus className="h-4 w-4" />
              Add new address
            </button>

            {showAddAddress && (
              <div className="mt-4 p-4 bg-gray-50 rounded-xl space-y-3">
                <div className="grid grid-cols-2 gap-3">
                  <div>
                    <label className="label">Full Name</label>
                    <input
                      className="input"
                      value={newAddress.name}
                      onChange={(e) => setNewAddress((p) => ({ ...p, name: e.target.value }))}
                    />
                  </div>
                  <div>
                    <label className="label">Phone</label>
                    <input
                      className="input"
                      value={newAddress.phone}
                      onChange={(e) => setNewAddress((p) => ({ ...p, phone: e.target.value }))}
                    />
                  </div>
                </div>
                <div>
                  <label className="label">Street Address</label>
                  <input
                    className="input"
                    value={newAddress.street}
                    onChange={(e) => setNewAddress((p) => ({ ...p, street: e.target.value }))}
                  />
                </div>
                <div className="grid grid-cols-2 gap-3">
                  <div>
                    <label className="label">City</label>
                    <input
                      className="input"
                      value={newAddress.city}
                      onChange={(e) => setNewAddress((p) => ({ ...p, city: e.target.value }))}
                    />
                  </div>
                  <div>
                    <label className="label">Country</label>
                    <input
                      className="input"
                      value={newAddress.country}
                      onChange={(e) => setNewAddress((p) => ({ ...p, country: e.target.value }))}
                    />
                  </div>
                </div>
                <div className="flex gap-2">
                  <button
                    onClick={() => createAddressMutation.mutate(newAddress)}
                    disabled={createAddressMutation.isPending}
                    className="btn-primary text-sm"
                  >
                    Save Address
                  </button>
                  <button
                    onClick={() => setShowAddAddress(false)}
                    className="btn-secondary text-sm"
                  >
                    Cancel
                  </button>
                </div>
              </div>
            )}
          </div>

          {/* Coupon */}
          <div className="card">
            <h2 className="font-bold text-gray-900 mb-4 flex items-center gap-2">
              <Tag className="h-5 w-5 text-primary-600" />
              Coupon Code
            </h2>

            {appliedCoupon ? (
              <div className="flex items-center justify-between bg-green-50 border border-green-200 rounded-xl px-4 py-3">
                <div>
                  <p className="font-medium text-green-800 text-sm">{appliedCoupon.code}</p>
                  <p className="text-xs text-green-600">
                    {appliedCoupon.discount_type === 'percentage'
                      ? `${appliedCoupon.discount_value}% off`
                      : `$${appliedCoupon.discount_value} off`}
                  </p>
                </div>
                <button
                  onClick={() => {
                    setAppliedCoupon(null)
                    setCouponCode('')
                  }}
                  className="text-green-600 hover:text-green-800"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
            ) : (
              <div className="flex gap-2">
                <input
                  type="text"
                  placeholder="Enter coupon code"
                  value={couponCode}
                  onChange={(e) => setCouponCode(e.target.value.toUpperCase())}
                  onKeyDown={(e) => e.key === 'Enter' && applyCoupon()}
                  className="input flex-1"
                />
                <button onClick={applyCoupon} className="btn-secondary">
                  Apply
                </button>
              </div>
            )}
            {couponError && (
              <p className="mt-1.5 text-xs text-red-500">{couponError}</p>
            )}
          </div>

          {/* Order Items */}
          <div className="card">
            <h2 className="font-bold text-gray-900 mb-4">Order Items</h2>
            <div className="space-y-3">
              {lines.map((line) => (
                <div key={line.product_id} className="flex justify-between text-sm py-2 border-b border-gray-50 last:border-0">
                  <div>
                    <p className="font-medium text-gray-900">{line.snapshot?.name}</p>
                    <p className="text-gray-500">Qty: {line.quantity}</p>
                  </div>
                  <span className="font-medium text-gray-900">
                    ${((line.snapshot?.price || 0) * line.quantity).toFixed(2)}
                  </span>
                </div>
              ))}
            </div>
          </div>
        </div>

        {/* Summary */}
        <div>
          <div className="card sticky top-20">
            <h2 className="font-bold text-gray-900 mb-4">Order Summary</h2>

            {currentAddress && (
              <div className="bg-gray-50 rounded-lg p-3 mb-4 text-sm">
                <p className="font-medium text-gray-700 flex items-center gap-1 mb-1">
                  <MapPin className="h-3.5 w-3.5" />
                  Delivery to:
                </p>
                <p className="text-gray-600">{currentAddress.name}</p>
                <p className="text-gray-500">
                  {currentAddress.street}, {currentAddress.city}
                </p>
              </div>
            )}

            <div className="space-y-2 text-sm mb-5">
              <div className="flex justify-between text-gray-600">
                <span>Subtotal</span>
                <span>${subtotal.toFixed(2)}</span>
              </div>
              {discount > 0 && (
                <div className="flex justify-between text-green-600">
                  <span>Discount</span>
                  <span>-${discount.toFixed(2)}</span>
                </div>
              )}
              <div className="flex justify-between text-gray-600">
                <span>Shipping</span>
                <span className="text-green-600">Free</span>
              </div>
              <div className="border-t border-gray-100 pt-2 flex justify-between font-bold text-gray-900 text-base">
                <span>Total</span>
                <span>${total.toFixed(2)}</span>
              </div>
            </div>

            <button
              onClick={handlePlaceOrder}
              disabled={placeOrderMutation.isPending || lines.length === 0 || !currentAddress}
              className="btn-primary w-full py-3"
            >
              <CheckCircle className="h-5 w-5" />
              {placeOrderMutation.isPending ? 'Placing Order...' : 'Place Order'}
            </button>
          </div>
        </div>
      </div>

      {stockConflict && (() => {
        const offending = lines.find((l) => l.product_id === stockConflict.productId)
        const name = offending?.snapshot?.name ?? `Product ${stockConflict.productId.slice(0, 8)}…`
        return (
        <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4">
          <div className="bg-white rounded-2xl p-6 max-w-md w-full shadow-xl">
            <h3 className="font-bold text-lg text-gray-900 mb-2">Stock unavailable</h3>
            <p className="text-sm text-gray-600 mb-4">{stockConflict.message}</p>
            <div className="bg-amber-50 border border-amber-200 rounded-lg p-3 mb-5 flex gap-3 items-start">
              {offending?.snapshot?.images?.[0] && (
                <img
                  src={offending.snapshot.images[0]}
                  alt={name}
                  className="w-12 h-12 rounded object-cover flex-shrink-0"
                />
              )}
              <div className="text-xs text-amber-800">
                <p className="font-semibold text-sm text-amber-900">{name}</p>
                <p className="mt-0.5">Requested: <span className="font-medium">{stockConflict.requested}</span></p>
                <p className="mt-1 text-amber-700">Reduce the quantity in your cart and try again.</p>
              </div>
            </div>
            <div className="flex gap-2 justify-end">
              <button
                onClick={() => {
                  if (stockConflict.productId) cartStore.remove(stockConflict.productId)
                  setStockConflict(null)
                }}
                className="btn-secondary text-sm"
              >
                Remove from cart
              </button>
              <button
                onClick={() => {
                  setStockConflict(null)
                  navigate('/cart')
                }}
                className="btn-primary text-sm"
              >
                Edit cart
              </button>
            </div>
          </div>
        </div>
        )
      })()}
    </div>
  )
}
