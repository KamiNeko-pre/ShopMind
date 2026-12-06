import axios from 'axios'
import {
  apiClient,
  clearTokens,
  getAccessToken,
  getRefreshToken,
  setTokens,
} from '@/api/client'
import type {
  AgentActionProposal,
  AgentSession,
  AgentSessionDetail,
  AgentSessionScene,
  AgentStreamEvent,
  AgentStreamEventType,
  BundleSolution,
  ConfirmProposalResponse,
  InsufficientStockConflictPayload,
} from '@/types'

const BASE_URL = '/api/v1'

export interface CreateAgentSessionRequest {
  scene?: AgentSessionScene
  active_order_id?: string
}

export interface StreamAgentChatParams {
  sessionId: string
  message: string
  signal?: AbortSignal
  model?: string
  temperature?: number
  maxTokens?: number
  onEvent: (event: AgentStreamEvent) => void
}

export class InsufficientStockConflictError extends Error {
  readonly code = 'INSUFFICIENT_STOCK'
  readonly payload: InsufficientStockConflictPayload
  readonly replanProposal?: AgentActionProposal | null
  readonly replanSolution?: BundleSolution | null
  readonly replanError?: string
  readonly productId?: string
  readonly requested?: number

  constructor(payload: InsufficientStockConflictPayload) {
    const message =
      payload.error?.message ||
      'Insufficient stock for one or more items in this proposal.'
    super(message)
    this.name = 'InsufficientStockConflictError'
    this.payload = payload
    this.replanProposal =
      payload.replan_proposal ?? payload.result?.replan_proposal ?? null
    this.replanSolution = payload.result?.replan_solution ?? null
    this.replanError =
      payload.result?.replan_error ?? payload.error?.details?.replan_error
    this.productId = payload.error?.details?.product_id
    this.requested = payload.error?.details?.requested
  }
}

export class ProposalQuoteChangedError extends Error {}

export async function createAgentSession(
  req: CreateAgentSessionRequest = {},
  signal?: AbortSignal
): Promise<AgentSession> {
  const res = await apiClient.post('/agent/sessions', req, { signal })
  return res.data.result
}

export async function getAgentSession(
  sessionId: string
): Promise<AgentSessionDetail> {
  const res = await apiClient.get(`/agent/sessions/${sessionId}`)
  return res.data.result
}

export async function confirmAgentProposal(
  proposalId: string,
  idempotencyKey: string
): Promise<ConfirmProposalResponse> {
  try {
    const res = await apiClient.post(
      `/agent/proposals/${proposalId}/confirm`,
      { idempotency_key: idempotencyKey },
      {
        headers: {
          'Idempotency-Key': idempotencyKey,
        },
      }
    )
    return res.data.result
  } catch (err) {
    if (axios.isAxiosError(err) && err.response?.status === 409) {
      const data = err.response.data as InsufficientStockConflictPayload | undefined
      if (data?.error?.code === 'INSUFFICIENT_STOCK') {
        throw new InsufficientStockConflictError(data)
      }
      if (data?.error?.code === 'QUOTE_CHANGED') {
        throw new ProposalQuoteChangedError(data.error.message || 'The total changed. Request a new quote.')
      }
    }
    throw err
  }
}

export async function rejectAgentProposal(
  proposalId: string,
  reason = ''
): Promise<AgentActionProposal> {
  const res = await apiClient.post(`/agent/proposals/${proposalId}/reject`, {
    reason,
  })
  return res.data.result
}

async function refreshAccessTokenWithFetch(signal?: AbortSignal): Promise<string> {
  const refreshToken = getRefreshToken()
  if (!refreshToken) {
    clearTokens()
    throw new Error('Authentication required. Please log in again.')
  }

  const refreshRes = await fetch(`${BASE_URL}/auth/refresh`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${refreshToken}`,
    },
    body: '{}',
    signal,
  })

  if (!refreshRes.ok) {
    clearTokens()
    throw new Error('Session expired. Please log in again.')
  }

  const body = (await refreshRes.json()) as {
    result?: { access_token?: string; refresh_token?: string }
  }
  const accessToken = body?.result?.access_token
  const nextRefreshToken = body?.result?.refresh_token
  if (!accessToken) {
    clearTokens()
    throw new Error('Refresh response missing access_token')
  }

  // Preserve existing refresh_token when backend only rotates access_token.
  setTokens(accessToken, nextRefreshToken)
  return accessToken
}

async function extractFetchErrorMessage(res: Response): Promise<string> {
  if (res.status === 503) {
    try {
      const body = (await res.json()) as {
        error?: { message?: string } | string
        message?: string
      }
      const detail =
        (typeof body.error === 'object' ? body.error?.message : body.error) ||
        body.message
      return (
        detail ||
        'AI assistant is currently unavailable (LLM service is not configured).'
      )
    } catch {
      return 'AI assistant is currently unavailable (LLM service is not configured).'
    }
  }

  try {
    const body = (await res.json()) as {
      error?: { message?: string } | string
      message?: string
    }
    const detail =
      (typeof body.error === 'object' ? body.error?.message : body.error) ||
      body.message
    if (detail) return detail
  } catch {
    // Ignore non-JSON error body
  }
  return `Chat stream request failed (${res.status})`
}

function parseSseBlock(rawBlock: string): AgentStreamEvent | null {
  const lines = rawBlock.split('\n')
  let eventName = ''
  const dataLines: string[] = []

  for (const rawLine of lines) {
    const line = rawLine.replace(/\r$/, '')
    if (!line || line.startsWith(':')) continue
    if (line.startsWith('event:')) {
      eventName = line.slice('event:'.length).trim()
    } else if (line.startsWith('data:')) {
      dataLines.push(line.slice('data:'.length).trimStart())
    }
  }

  if (dataLines.length === 0) {
    return null
  }

  const rawData = dataLines.join('\n')
  try {
    const parsed = JSON.parse(rawData) as AgentStreamEvent
    if (!parsed.type && eventName) {
      parsed.type = eventName as AgentStreamEventType
    }
    return parsed
  } catch {
    return {
      type: (eventName || 'error') as AgentStreamEventType,
      error: rawData,
    }
  }
}

export async function streamAgentChat({
  sessionId,
  message,
  signal,
  model,
  temperature,
  maxTokens,
  onEvent,
}: StreamAgentChatParams): Promise<void> {
  const payload = JSON.stringify({
    session_id: sessionId,
    message,
    ...(model ? { model } : {}),
    ...(temperature !== undefined ? { temperature } : {}),
    ...(maxTokens !== undefined ? { max_tokens: maxTokens } : {}),
  })

  const performStreamFetch = (token: string | null) =>
    fetch(`${BASE_URL}/agent/chat/stream`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'text/event-stream',
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
      body: payload,
      signal,
    })

  let response = await performStreamFetch(getAccessToken())

  if (response.status === 401) {
    const freshToken = await refreshAccessTokenWithFetch(signal)
    response = await performStreamFetch(freshToken)
  }

  if (!response.ok) {
    throw new Error(await extractFetchErrorMessage(response))
  }

  if (!response.body) {
    throw new Error('Streaming response body is unavailable')
  }

  const reader = response.body.getReader()
  const decoder = new TextDecoder('utf-8')
  let buffer = ''

  const cancelReader = () => {
    reader.cancel().catch(() => {})
  }
  if (signal) {
    if (signal.aborted) {
      cancelReader()
      return
    }
    signal.addEventListener('abort', cancelReader, { once: true })
  }

  let hasTerminalEvent = false
  let terminalError: string | undefined
  const dispatch = (event: AgentStreamEvent) => {
    if (event.type === 'error') {
      terminalError = event.error || 'The agent could not finish this reply.'
    }
    if (event.type === 'done' || event.type === 'proposal' || event.type === 'error') {
      hasTerminalEvent = true
    }
    onEvent(event)
  }

  try {
    while (true) {
      if (signal?.aborted) {
        return
      }
      const { value, done } = await reader.read()
      if (done) {
        break
      }
      buffer = (buffer + decoder.decode(value, { stream: true })).replace(
        /\r\n/g,
        '\n'
      )

      let separatorIndex = buffer.indexOf('\n\n')
      while (separatorIndex !== -1) {
        const block = buffer.slice(0, separatorIndex)
        buffer = buffer.slice(separatorIndex + 2)
        const event = parseSseBlock(block)
        if (event) {
          dispatch(event)
        }
        separatorIndex = buffer.indexOf('\n\n')
      }
    }

    buffer += decoder.decode().replace(/\r\n/g, '\n')
    if (buffer.trim()) {
      const trailingEvent = parseSseBlock(buffer)
      if (trailingEvent) {
        dispatch(trailingEvent)
      }
    }
    if (signal?.aborted) return
    if (terminalError) throw new Error(terminalError)
    if (!hasTerminalEvent) throw new Error('The agent stream ended before completion.')
  } finally {
    if (signal) {
      signal.removeEventListener('abort', cancelReader)
    }
    reader.releaseLock()
  }
}

export const agentApi = {
  createSession: createAgentSession,
  getSession: getAgentSession,
  confirmProposal: confirmAgentProposal,
  rejectProposal: rejectAgentProposal,
  streamChat: streamAgentChat,
}
