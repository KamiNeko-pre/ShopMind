import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  ACCESS_TOKEN_KEY,
  REFRESH_TOKEN_KEY,
  apiClient,
  setTokens,
} from './client'
import {
  InsufficientStockConflictError,
  confirmAgentProposal,
  streamAgentChat,
} from './agent'
import type { AgentStreamEvent } from '@/types'

function createSseStream(chunks: string[]): ReadableStream<Uint8Array> {
  const encoder = new TextEncoder()
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(encoder.encode(chunk))
      }
      controller.close()
    },
  })
}

describe('agent API client', () => {
  const originalAdapter = apiClient.defaults.adapter

  beforeEach(() => {
    localStorage.clear()
    vi.restoreAllMocks()
  })

  afterEach(() => {
    localStorage.clear()
    apiClient.defaults.adapter = originalAdapter
    vi.restoreAllMocks()
  })

  it('streamAgentChat refreshes access_token on 401, preserves refresh_token, and replays SSE stream', async () => {
    setTokens('expired-access', 'keep-refresh-token')

    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            result: {
              access_token: 'fresh-access',
            },
          }),
          {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          }
        )
      )
      .mockResolvedValueOnce(
        new Response(
          createSseStream([
            'event: meta\ndata: {"type":"meta","step_no":1}\n\n',
            'event: delta\ndata: {"type":"delta","delta":"Hello "}\n\n',
            'event: delta\ndata: {"type":"delta","delta":"GoShop"}\n\n',
            'event: done\ndata: {"type":"done","final_status":"answered"}\n\n',
          ]),
          {
            status: 200,
            headers: { 'Content-Type': 'text/event-stream' },
          }
        )
      )

    vi.stubGlobal('fetch', fetchMock)

    const received: AgentStreamEvent[] = []
    await streamAgentChat({
      sessionId: 'sess-1',
      message: 'Recommend a bundle',
      onEvent: (ev) => received.push(ev),
    })

    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/agent/chat/stream')
    expect(fetchMock.mock.calls[0][1]?.headers).toEqual(
      expect.objectContaining({
        Authorization: 'Bearer expired-access',
      })
    )

    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/auth/refresh')
    expect(fetchMock.mock.calls[1][1]?.headers).toEqual(
      expect.objectContaining({
        Authorization: 'Bearer keep-refresh-token',
      })
    )

    expect(fetchMock.mock.calls[2][0]).toBe('/api/v1/agent/chat/stream')
    expect(fetchMock.mock.calls[2][1]?.headers).toEqual(
      expect.objectContaining({
        Authorization: 'Bearer fresh-access',
      })
    )

    expect(localStorage.getItem(ACCESS_TOKEN_KEY)).toBe('fresh-access')
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('keep-refresh-token')
    expect(received.map((e) => e.type)).toEqual(['meta', 'delta', 'delta', 'done'])
    expect(
      received
        .filter((e) => e.type === 'delta')
        .map((e) => e.delta)
        .join('')
    ).toBe('Hello GoShop')
  })

  it('streamAgentChat handles SSE frames and CRLF split across chunk boundaries', async () => {
    setTokens('valid-access', 'valid-refresh')

    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(
        createSseStream([
          'event: de',
          'lta\r',
          '\ndata: {"type":"delta","de',
          'lta":"Split "}\r\n\r\nevent: do',
          'ne\ndata: {"type":"done","final_status":"answered","content":"Done"}\n\n',
        ]),
        {
          status: 200,
          headers: { 'Content-Type': 'text/event-stream' },
        }
      )
    )
    vi.stubGlobal('fetch', fetchMock)

    const received: AgentStreamEvent[] = []
    await streamAgentChat({
      sessionId: 'sess-split',
      message: 'Test split',
      onEvent: (ev) => received.push(ev),
    })

    expect(received).toEqual([
      { type: 'delta', delta: 'Split ' },
      { type: 'done', final_status: 'answered', content: 'Done' },
    ])
  })

  it('rejects a stream that closes after a delta without a terminal event', async () => {
    setTokens('valid-access', 'valid-refresh')
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(
      createSseStream(['event: delta\ndata: {"type":"delta","delta":"Partial reply"}\n\n']),
      { status: 200, headers: { 'Content-Type': 'text/event-stream' } }
    )))
    const onEvent = vi.fn()
    await expect(streamAgentChat({ sessionId: 'sess-1', message: 'Find a product', onEvent }))
      .rejects.toThrow('ended before completion')
    expect(onEvent).toHaveBeenCalledWith(expect.objectContaining({ type: 'delta' }))
  })

  it('streamAgentChat aborts immediately when AbortSignal triggers', async () => {
    setTokens('valid-access', 'valid-refresh')
    const controller = new AbortController()
    let cancelCalled = false

    const pendingStream = new ReadableStream<Uint8Array>({
      pull() {
        return new Promise(() => {
          // Intentionally keep stream open until aborted
        })
      },
      cancel() {
        cancelCalled = true
      },
    })

    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(pendingStream, {
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
      })
    )
    vi.stubGlobal('fetch', fetchMock)

    const streamPromise = streamAgentChat({
      sessionId: 'sess-abort',
      message: 'Stream forever',
      signal: controller.signal,
      onEvent: vi.fn(),
    })

    await new Promise((r) => setTimeout(r, 10))
    controller.abort()
    await streamPromise

    expect(cancelCalled).toBe(true)
    expect(fetchMock.mock.calls[0][1]?.signal).toBe(controller.signal)
  })

  it('streamAgentChat returns readable error on 503 LLM unavailable', async () => {
    setTokens('valid-access', 'valid-refresh')
    const fetchMock = vi.fn().mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          error: { message: 'LLM provider is not configured' },
        }),
        { status: 503, headers: { 'Content-Type': 'application/json' } }
      )
    )
    vi.stubGlobal('fetch', fetchMock)

    await expect(
      streamAgentChat({
        sessionId: 'sess-503',
        message: 'Hello',
        onEvent: vi.fn(),
      })
    ).rejects.toThrow('LLM provider is not configured')
  })

  it('confirmAgentProposal sends Idempotency-Key header and surfaces 409 INSUFFICIENT_STOCK with replan_proposal', async () => {
    setTokens('valid-access', 'valid-refresh')
    let capturedKey = ''

    apiClient.defaults.adapter = async (config) => {
      capturedKey = String(config.headers?.['Idempotency-Key'] ?? '')
      throw new (await import('axios')).default.AxiosError(
        'Conflict',
        'ERR_BAD_REQUEST',
        config,
        undefined,
        {
          status: 409,
          statusText: 'Conflict',
          headers: {},
          config,
          data: {
            result: {
              replan_proposal: {
                id: 'prop-replan-1',
                action_type: 'place_order',
                required_role: 'customer',
                status: 'pending_approval',
                payload_json: { lines: [{ product_id: 'p-sub', quantity: 1 }] },
                dry_run_result_json: { final_price: 88, free_shipping: true },
              },
              replan_error: '',
            },
            replan_proposal: {
              id: 'prop-replan-1',
            },
            error: {
              code: 'INSUFFICIENT_STOCK',
              message: 'insufficient stock for product p-1',
              details: {
                product_id: 'p-1',
                requested: 2,
              },
            },
          },
        }
      )
    }

    try {
      await confirmAgentProposal('prop-1', 'idem-uuid-123')
      expect.fail('Expected InsufficientStockConflictError')
    } catch (err) {
      expect(capturedKey).toBe('idem-uuid-123')
      expect(err).toBeInstanceOf(InsufficientStockConflictError)
      const conflictErr = err as InsufficientStockConflictError
      expect(conflictErr.replanProposal?.id).toBe('prop-replan-1')
      expect(conflictErr.productId).toBe('p-1')
    }
  })
})
