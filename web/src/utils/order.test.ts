import { describe, expect, it } from 'vitest'

import {
  ORDER_PROGRESS_STEPS,
  ORDER_STATUSES,
  calculateCheckoutTotal,
  getOrderDiscountAmount,
  getOrderFinalPrice,
  getOrderStatusColor,
  getOrderStatusLabel,
  isOrderCancellable,
} from './order'

describe('order utilities', () => {
  it('defines the 7 backend order statuses and progress steps', () => {
    expect(ORDER_STATUSES).toEqual([
      'new',
      'pending_payment',
      'paid',
      'in-progress',
      'done',
      'cancelled',
      'payment_failed',
    ])
    expect(ORDER_PROGRESS_STEPS).toEqual([
      'new',
      'pending_payment',
      'paid',
      'in-progress',
      'done',
    ])
  })

  it('identifies cancellable statuses accurately', () => {
    expect(isOrderCancellable('new')).toBe(true)
    expect(isOrderCancellable('pending_payment')).toBe(true)
    expect(isOrderCancellable('payment_failed')).toBe(true)

    expect(isOrderCancellable('paid')).toBe(false)
    expect(isOrderCancellable('in-progress')).toBe(false)
    expect(isOrderCancellable('done')).toBe(false)
    expect(isOrderCancellable('cancelled')).toBe(false)
    expect(isOrderCancellable('unknown')).toBe(false)
  })

  it('maps status labels and badge colors with safe fallbacks', () => {
    expect(getOrderStatusLabel('pending_payment')).toBe('Pending Payment')
    expect(getOrderStatusLabel('in-progress')).toBe('In Progress')
    expect(getOrderStatusLabel('custom')).toBe('custom')

    expect(getOrderStatusColor('done')).toBe('badge-success')
    expect(getOrderStatusColor('payment_failed')).toBe('badge-danger')
    expect(getOrderStatusColor('custom')).toBe('badge-default')
  })

  it('computes final price and discount amount from order fields', () => {
    expect(
      getOrderFinalPrice({ total_price: 100, discount_amount: 20, final_price: 80 })
    ).toBe(80)
    expect(
      getOrderDiscountAmount({ total_price: 100, discount_amount: 20, final_price: 80 })
    ).toBe(20)

    // Explicit 0 final_price should not fall back to total_price
    expect(
      getOrderFinalPrice({ total_price: 50, discount_amount: 50, final_price: 0 })
    ).toBe(0)

    // Falls back to total_price - discount_amount when final_price is omitted
    expect(
      getOrderFinalPrice({ total_price: 100, discount_amount: 15 })
    ).toBe(85)

    // Falls back to total_price when neither discount nor final_price is present
    expect(getOrderFinalPrice({ total_price: 120 })).toBe(120)
    expect(getOrderDiscountAmount({ total_price: 120 })).toBe(0)
  })

  it('computes checkout total without adding hidden shipping fees below $50', () => {
    expect(calculateCheckoutTotal(25)).toBe(25)
    expect(calculateCheckoutTotal(49.99, 10)).toBeCloseTo(39.99, 2)
    expect(calculateCheckoutTotal(20, 30)).toBe(0)
  })
})
