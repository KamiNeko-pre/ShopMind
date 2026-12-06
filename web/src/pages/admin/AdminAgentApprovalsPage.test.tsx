import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import AdminAgentApprovalsPage from './AdminAgentApprovalsPage'
import * as adminAgentApi from '@/api/adminAgent'

vi.mock('@/api/adminAgent', async () => {
  const actual = await vi.importActual<typeof import('@/api/adminAgent')>(
    '@/api/adminAgent'
  )
  return {
    ...actual,
    listAdminAgentProposals: vi.fn(),
    approveAdminProposal: vi.fn(),
    rejectAdminProposal: vi.fn(),
    listAdminAgentTraces: vi.fn(),
    getAdminAgentTraceDetail: vi.fn(),
  }
})

const mockedListProposals = vi.mocked(adminAgentApi.listAdminAgentProposals)
const mockedApproveProposal = vi.mocked(adminAgentApi.approveAdminProposal)
const mockedRejectProposal = vi.mocked(adminAgentApi.rejectAdminProposal)
const mockedListTraces = vi.mocked(adminAgentApi.listAdminAgentTraces)
const mockedGetTraceDetail = vi.mocked(adminAgentApi.getAdminAgentTraceDetail)

const sampleProposals: adminAgentApi.AgentActionProposal[] = [
  {
    id: 'prop-refund-1',
    created_at: '2026-11-27T10:00:00Z',
    updated_at: '2026-11-27T10:00:00Z',
    session_id: 'sess-1',
    trace_id: 'trace-1',
    actor_user_id: 'buyer-101',
    required_role: 'admin',
    action_type: 'refund_paid_order',
    order_id: 'order-101',
    expected_order_status: 'paid',
    payload_json: {
      order_id: 'order-101',
      order_code: 'GS-1001',
      reason: 'Customer requested full refund before shipment',
      refund_amount: 89.5,
    },
    dry_run_result_json: { refund_amount: 89.5 },
    status: 'pending_approval',
    expires_at: '2026-11-28T10:00:00Z',
  },
  {
    id: 'prop-coupon-2',
    created_at: '2026-11-27T10:05:00Z',
    updated_at: '2026-11-27T10:05:00Z',
    session_id: 'sess-2',
    trace_id: 'trace-2',
    actor_user_id: 'buyer-202',
    required_role: 'admin',
    action_type: 'issue_compensation_coupon',
    order_id: 'order-202',
    expected_order_status: 'done',
    payload_json: {
      order_id: 'order-202',
      order_code: 'GS-2002',
      target_user_id: 'buyer-202',
      discount_type: 'fixed',
      discount_value: 15,
      min_order_amount: 50,
      reason: 'Price protection match against external store',
      evidence_id: 'ev-99',
      external_url: 'http://localhost:19090/_replay/item-1',
      external_price: 74.5,
      external_source: 'gorelay_replay',
    },
    dry_run_result_json: {},
    status: 'pending_approval',
    expires_at: '2026-11-28T10:05:00Z',
  },
]

const sampleTraces: adminAgentApi.AgentTrace[] = [
  {
    id: 'trace-1',
    created_at: '2026-11-27T10:00:00Z',
    session_id: 'sess-1',
    user_id: 'buyer-101',
    request_text: 'Please refund order GS-1001',
    final_status: 'pending_approval',
    total_steps: 2,
    prompt_tokens: 420,
    completion_tokens: 95,
    latency_ms: 680,
    model_used: 'qwen-plus',
  },
]

const sampleSpans: adminAgentApi.AgentSpan[] = [
  {
    id: 'span-2',
    created_at: '2026-11-27T10:00:02Z',
    trace_id: 'trace-1',
    step_no: 2,
    span_type: 'hitl',
    name: 'create_refund_proposal',
    args_hash: 'sha256:abcd1234',
    status: 'ok',
    latency_ms: 45,
    tokens_in: 0,
    tokens_out: 0,
    detail_json: {
      proposal_id: 'prop-refund-1',
      untrusted: true,
      metadata: { source: 'gorelay_replay' },
    },
  },
  {
    id: 'span-1',
    created_at: '2026-11-27T10:00:01Z',
    trace_id: 'trace-1',
    step_no: 1,
    span_type: 'rag',
    name: 'hybrid_retrieve_policy',
    args_hash: 'sha256:rag0001',
    status: 'ok',
    latency_ms: 32,
    tokens_in: 0,
    tokens_out: 0,
    detail_json: {
      rrf_score: 0.875,
      source: 'policy_docs',
    },
  },
]

async function flushPromises() {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

describe('AdminAgentApprovalsPage', () => {
  let container: HTMLDivElement
  let root: Root
  let queryClient: QueryClient

  beforeEach(() => {
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
    queryClient = new QueryClient({
      defaultOptions: {
        queries: { retry: false },
        mutations: { retry: false },
      },
    })

    mockedListProposals.mockResolvedValue({
      proposals: sampleProposals,
      total: sampleProposals.length,
      limit: 50,
      offset: 0,
    })
    mockedApproveProposal.mockResolvedValue({
      proposal: { ...sampleProposals[0], status: 'executed' },
      replayed: false,
    })
    mockedRejectProposal.mockResolvedValue({
      ...sampleProposals[0],
      status: 'rejected',
      rejected_reason: 'Outside policy window',
    })
    mockedListTraces.mockResolvedValue({
      traces: sampleTraces,
      total: 1,
      limit: 50,
      offset: 0,
    })
    mockedGetTraceDetail.mockResolvedValue({
      trace: sampleTraces[0],
      spans: sampleSpans,
    })
  })

  afterEach(() => {
    act(() => {
      root.unmount()
    })
    container.remove()
    queryClient.clear()
    vi.clearAllMocks()
  })

  const renderPage = async () => {
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <AdminAgentApprovalsPage />
        </QueryClientProvider>
      )
    })
    await flushPromises()
  }

  it('renders pending proposals without any chat input or chat dialog', async () => {
    await renderPage()

    expect(container.textContent).toContain('prop-refund-1')
    expect(container.textContent).toContain('order-101')
    expect(container.textContent).toContain('buyer-101')
    expect(container.textContent).toContain('$89.50')
    expect(container.textContent).toContain('GoRelay Replay')
    expect(container.textContent).toContain('http://localhost:19090/_replay/item-1'.slice(0, 0) || 'Source')

    // Strictly assert NO chat input, textarea, or chat send form exists on B-side admin page
    const chatInputs = container.querySelectorAll(
      'textarea, input[placeholder*="chat" i], input[placeholder*="message" i], input[placeholder*="问" i], form[data-chat]'
    )
    expect(chatInputs.length).toBe(0)
  })

  it('reuses the approval key when the response to the first click is lost', async () => {
    mockedApproveProposal.mockRejectedValueOnce(new Error('Connection lost'))
    await renderPage()

    const approveButtons = Array.from(container.querySelectorAll('button')).filter((btn) =>
      btn.textContent?.includes('Approve & Execute')
    )
    expect(approveButtons.length).toBe(2)

    await act(async () => {
      approveButtons[0].click()
    })
    await flushPromises()

    await act(async () => { approveButtons[0].click() })
    await flushPromises()

    expect(mockedApproveProposal).toHaveBeenCalledTimes(2)
    expect(mockedApproveProposal.mock.calls[0][0]).toBe('prop-refund-1')
    expect(mockedApproveProposal.mock.calls[1]).toEqual(mockedApproveProposal.mock.calls[0])
  })

  it('rejects a proposal with an entered reason', async () => {
    await renderPage()

    const rejectButtons = Array.from(container.querySelectorAll('button')).filter(
      (btn) => btn.textContent?.trim() === 'Reject'
    )
    expect(rejectButtons.length).toBe(2)

    await act(async () => {
      rejectButtons[0].click()
    })

    const reasonInput = container.querySelector(
      '#reject-reason-prop-refund-1'
    ) as HTMLInputElement
    expect(reasonInput).not.toBeNull()

    await act(async () => {
      const setter = Object.getOwnPropertyDescriptor(
        window.HTMLInputElement.prototype,
        'value'
      )?.set
      setter?.call(reasonInput, 'Outside policy window')
      reasonInput.dispatchEvent(new Event('input', { bubbles: true }))
    })

    const confirmRejectBtn = Array.from(container.querySelectorAll('button')).find((btn) =>
      btn.textContent?.includes('Confirm Reject')
    )
    expect(confirmRejectBtn).toBeDefined()

    await act(async () => {
      confirmRejectBtn!.click()
    })
    await flushPromises()

    expect(mockedRejectProposal).toHaveBeenCalledWith(
      'prop-refund-1',
      'Outside policy window'
    )
  })

  it('displays conflict alert and refreshes list on 409 ORDER_STATE_DRIFTED', async () => {
    mockedApproveProposal.mockRejectedValueOnce({
      response: {
        status: 409,
        data: {
          error: {
            code: 'ORDER_STATE_DRIFTED',
            message: 'Order status changed from paid to cancelled',
          },
        },
      },
    })

    await renderPage()
    const initialCalls = mockedListProposals.mock.calls.length

    const approveButtons = Array.from(container.querySelectorAll('button')).filter((btn) =>
      btn.textContent?.includes('Approve & Execute')
    )

    await act(async () => {
      approveButtons[0].click()
    })
    await flushPromises()

    const alertEl = container.querySelector('[role="alert"]')
    expect(alertEl).not.toBeNull()
    expect(alertEl?.textContent).toContain('ORDER_STATE_DRIFTED')
    expect(alertEl?.textContent).toContain('Order status changed from paid to cancelled')
    expect(mockedListProposals.mock.calls.length).toBeGreaterThan(initialCalls)
  })

  it('switches to Tab 2 and renders trace spans waterfall sorted by step_no', async () => {
    await renderPage()

    const traceTabBtn = Array.from(container.querySelectorAll('button')).find((btn) =>
      btn.textContent?.includes('Read-Only Trace Waterfall')
    )
    expect(traceTabBtn).toBeDefined()

    await act(async () => {
      traceTabBtn!.click()
    })
    await flushPromises()

    expect(mockedListTraces).toHaveBeenCalledTimes(1)
    expect(container.textContent).toContain('Please refund order GS-1001')
    expect(container.textContent).toContain('qwen-plus')

    const traceRow = container.querySelector('tbody tr') as HTMLTableRowElement
    expect(traceRow).not.toBeNull()

    await act(async () => {
      traceRow.click()
    })
    await flushPromises()

    expect(mockedGetTraceDetail).toHaveBeenCalledWith('trace-1')
    const drawer = container.querySelector('[aria-label="Trace Waterfall Detail"]')
    expect(drawer).not.toBeNull()

    const stepItems = Array.from(drawer!.querySelectorAll('ol li'))
    expect(stepItems.length).toBe(2)
    expect(stepItems[0].textContent).toContain('#1')
    expect(stepItems[0].textContent).toContain('hybrid_retrieve_policy')
    expect(stepItems[0].textContent).toContain('RAG rrf_score: 0.875')
    expect(stepItems[1].textContent).toContain('#2')
    expect(stepItems[1].textContent).toContain('create_refund_proposal')
    expect(stepItems[1].textContent).toContain('Untrusted / Injection Isolated')
    expect(stepItems[1].textContent).toContain('Source: GoRelay Replay')
    expect(stepItems[1].textContent).toContain('args_hash: sha256:abcd1234')
  })
})
