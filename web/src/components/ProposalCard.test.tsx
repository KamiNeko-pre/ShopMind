import { act, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import ProposalCard from './ProposalCard'
import * as agentApi from '@/api/agent'
import type { AgentActionProposal } from '@/types'

function renderComponent(element: React.ReactElement) {
  const container = document.createElement('div')
  document.body.appendChild(container)
  const root: Root = createRoot(container)
  act(() => {
    root.render(element)
  })
  return {
    container,
    unmount: () => {
      act(() => {
        root.unmount()
      })
      container.remove()
    },
  }
}

function makeProposal(
  overrides: Partial<AgentActionProposal> = {}
): AgentActionProposal {
  return {
    id: 'prop-1',
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    session_id: 'sess-1',
    actor_user_id: 'user-1',
    required_role: 'customer',
    action_type: 'place_order',
    expected_order_status: '',
    payload_json: {
      lines: [{ product_id: 'prod-a', product_name: 'Wireless Mouse', quantity: 1, unit_price: 50 }],
      coupon_code: 'SAVE10',
    },
    dry_run_result_json: {
      lines: [
        {
          product_id: 'prod-a',
          product_name: 'Wireless Mouse',
          quantity: 1,
          unit_price: 50,
        },
      ],
      coupon_code: 'SAVE10',
      total_price: 50,
      discount_amount: 10,
      final_price: 40,
      free_shipping: true,
      avg_rating: 4.8,
      savings_reason: 'Best value',
    },
    status: 'pending_approval',
    expires_at: '2026-01-01T00:15:00Z',
    ...overrides,
  }
}

describe('ProposalCard', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    document.body.innerHTML = ''
    vi.restoreAllMocks()
  })

  it('never renders a confirm button for required_role="admin" proposals and shows read-only approval badge', () => {
    const adminProposal = makeProposal({
      id: 'prop-admin-1',
      required_role: 'admin',
      action_type: 'refund_paid_order',
      order_id: 'order-1',
      payload_json: {
        order_id: 'order-1',
        order_code: 'ORD-1001',
        reason: 'Defective item',
        refund_amount: 50,
      },
      dry_run_result_json: { refund_amount: 50 },
    })

    const { container, unmount } = renderComponent(
      <ProposalCard proposal={adminProposal} />
    )

    expect(container.textContent).toContain('Submitted for Merchant Approval')
    expect(container.textContent).toContain('等待商家后台审批')
    expect(container.querySelectorAll('button')).toHaveLength(0)

    unmount()
  })

  it('switches in-place to replan_proposal when Confirm Order hits 409 INSUFFICIENT_STOCK', async () => {
    const original = makeProposal({ id: 'prop-orig' })
    const replanProposal = makeProposal({
      id: 'prop-replan',
      payload_json: {
        lines: [{ product_id: 'prod-b', product_name: 'Ergonomic Mouse Pro', quantity: 1, unit_price: 48 }],
        coupon_code: 'SAVE10',
      },
      dry_run_result_json: {
        lines: [
          {
            product_id: 'prod-b',
            product_name: 'Ergonomic Mouse Pro',
            quantity: 1,
            unit_price: 48,
          },
        ],
        coupon_code: 'SAVE10',
        total_price: 48,
        discount_amount: 10,
        final_price: 38,
        free_shipping: true,
        avg_rating: 4.9,
        savings_reason: 'In-stock substitute within budget',
      },
    })

    vi.spyOn(agentApi, 'confirmAgentProposal').mockRejectedValueOnce(
      new agentApi.InsufficientStockConflictError({
        result: {
          replan_proposal: replanProposal,
          replan_solution: {
            lines: [],
            total_price: 48,
            discount_amount: 10,
            final_price: 38,
            free_shipping: true,
            avg_rating: 4.9,
            savings_reason: 'In-stock substitute within budget',
          },
        },
        replan_proposal: replanProposal,
        error: {
          code: 'INSUFFICIENT_STOCK',
          message: 'Wireless Mouse is out of stock',
          details: { product_id: 'prod-a', requested: 1 },
        },
      })
    )

    const onReplaced = vi.fn()
    const { container, unmount } = renderComponent(
      <ProposalCard proposal={original} onReplaced={onReplaced} />
    )

    expect(container.textContent).toContain('Wireless Mouse')
    expect(container.textContent).toContain('Free Shipping')

    const confirmBtn = Array.from(container.querySelectorAll('button')).find(
      (btn) => btn.textContent?.includes('Confirm Order')
    )
    expect(confirmBtn).toBeDefined()

    await act(async () => {
      confirmBtn!.click()
      await Promise.resolve()
    })

    expect(onReplaced).toHaveBeenCalledWith('prop-orig', replanProposal)
    expect(container.textContent).toContain('Ergonomic Mouse Pro')
    expect(
      container.querySelector('[data-testid="replan-substitution-banner"]')
        ?.textContent
    ).toContain('Wireless Mouse is out of stock')

    unmount()
  })

  it('preserves substitution banner when parent slot updates proposal via onReplaced with stable slotKey', async () => {
    const original = makeProposal({ id: 'prop-orig-slot' })
    const replanProposal = makeProposal({
      id: 'prop-replan-slot',
      payload_json: {
        lines: [{ product_id: 'prod-b', product_name: 'Ergonomic Mouse Pro', quantity: 1, unit_price: 48 }],
      },
      dry_run_result_json: {
        lines: [
          {
            product_id: 'prod-b',
            product_name: 'Ergonomic Mouse Pro',
            quantity: 1,
            unit_price: 48,
          },
        ],
        total_price: 48,
        discount_amount: 0,
        final_price: 48,
        free_shipping: true,
        savings_reason: 'In-stock substitute within budget',
      },
    })

    vi.spyOn(agentApi, 'confirmAgentProposal').mockRejectedValueOnce(
      new agentApi.InsufficientStockConflictError({
        result: {
          replan_proposal: replanProposal,
          replan_solution: {
            lines: [],
            total_price: 48,
            discount_amount: 0,
            final_price: 48,
            free_shipping: true,
            avg_rating: 4.9,
            savings_reason: 'In-stock substitute within budget',
          },
        },
        replan_proposal: replanProposal,
        error: {
          code: 'INSUFFICIENT_STOCK',
          message: 'Wireless Mouse is out of stock',
          details: { product_id: 'prod-a', requested: 1 },
        },
      })
    )

    function StableSlotWrapper() {
      const [slots, setSlots] = useState([
        { slotKey: original.id, proposal: original },
      ])
      return (
        <div>
          {slots.map(({ slotKey, proposal }) => (
            <ProposalCard
              key={slotKey}
              proposal={proposal}
              onReplaced={(oldId, nextProposal) => {
                setSlots((prev) =>
                  prev.map((slot) =>
                    slot.proposal.id === oldId
                      ? { ...slot, proposal: nextProposal }
                      : slot
                  )
                )
              }}
            />
          ))}
        </div>
      )
    }

    const { container, unmount } = renderComponent(<StableSlotWrapper />)
    const confirmBtn = Array.from(container.querySelectorAll('button')).find(
      (btn) => btn.textContent?.includes('Confirm Order')
    )
    expect(confirmBtn).toBeDefined()

    await act(async () => {
      confirmBtn!.click()
      await Promise.resolve()
    })

    const banner = container.querySelector(
      '[data-testid="replan-substitution-banner"]'
    )
    expect(banner?.textContent).toContain('Wireless Mouse is out of stock')
    expect(banner?.textContent).toContain('In-stock substitute within budget')
    expect(container.textContent).toContain('Ergonomic Mouse Pro')
    expect(container.textContent).toContain('ID: prop-replan-slot')

    unmount()
  })
})
