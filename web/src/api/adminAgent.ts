import apiClient from './client'

export type ProposalStatus =
  | 'pending_approval'
  | 'executed'
  | 'rejected'
  | 'expired'
  | 'conflicted'

export type ProposalActionType =
  | 'place_order'
  | 'refund_paid_order'
  | 'issue_compensation_coupon'
  | string

export interface RefundPaidOrderPayload {
  order_id: string
  order_code?: string
  reason: string
  refund_amount: number
  currency?: string
}

export interface IssueCompCouponPayload {
  order_id: string
  order_code?: string
  target_user_id: string
  discount_type: string
  discount_value: number
  min_order_amount: number
  reason: string
  evidence_id?: string
  external_url?: string
  external_price?: number
  external_source?: string
}

export type ProposalPayload =
  | RefundPaidOrderPayload
  | IssueCompCouponPayload
  | Record<string, unknown>

export interface AgentActionProposal {
  id: string
  created_at: string
  updated_at: string
  session_id: string
  trace_id?: string
  actor_user_id: string
  required_role: 'customer' | 'admin' | string
  action_type: ProposalActionType
  order_id?: string
  expected_order_status: string
  expected_order_updated_at?: string
  payload_json: ProposalPayload
  dry_run_result_json: Record<string, unknown>
  status: ProposalStatus | string
  expires_at: string
  confirm_idempotency_key?: string
  confirmed_by?: string
  confirmed_at?: string
  rejected_reason?: string
  result_json?: Record<string, unknown>
  error_message?: string
}

export interface AgentTrace {
  id: string
  created_at: string
  session_id: string
  user_id: string
  request_text: string
  final_status: string
  total_steps: number
  prompt_tokens: number
  completion_tokens: number
  latency_ms: number
  model_used: string
  error_message?: string
}

export interface AgentSpan {
  id: string
  created_at: string
  trace_id: string
  step_no: number
  span_type: 'llm' | 'tool' | 'rag' | 'solver' | 'guard' | 'hitl' | string
  name: string
  args_hash?: string
  status: 'ok' | 'schema_retry' | 'loop_broken' | 'error' | 'fallback' | string
  latency_ms: number
  tokens_in: number
  tokens_out: number
  detail_json: Record<string, unknown>
}

export interface ListAdminProposalsParams {
  status?: string
  limit?: number
  offset?: number
}

export interface ListAdminProposalsResponse {
  proposals: AgentActionProposal[]
  total: number
  limit: number
  offset: number
}

export interface ConfirmAdminProposalResponse {
  proposal: AgentActionProposal
  replayed: boolean
  order?: Record<string, unknown>
  payment_refund?: Record<string, unknown>
}

export interface ListAdminTracesParams {
  limit?: number
  offset?: number
}

export interface ListAdminTracesResponse {
  traces: AgentTrace[]
  total: number
  limit: number
  offset: number
}

export interface GetAdminTraceDetailResponse {
  trace: AgentTrace
  spans: AgentSpan[]
}

export const adminAgentApi = {
  listAdminAgentProposals: async (
    params?: ListAdminProposalsParams
  ): Promise<ListAdminProposalsResponse> => {
    const queryParams = {
      ...params,
      status: params?.status && params.status !== 'all' ? params.status : undefined,
    }
    const response = await apiClient.get('/admin/agent/proposals', {
      params: queryParams,
    })
    const result = response.data?.result ?? {}
    return {
      proposals: result.proposals ?? [],
      total: result.total ?? 0,
      limit: result.limit ?? params?.limit ?? 20,
      offset: result.offset ?? params?.offset ?? 0,
    }
  },

  approveAdminProposal: async (
    id: string,
    idempotencyKey: string
  ): Promise<ConfirmAdminProposalResponse> => {
    const response = await apiClient.post(
      `/agent/proposals/${id}/confirm`,
      {},
      {
        headers: {
          'Idempotency-Key': idempotencyKey,
        },
      }
    )
    return response.data?.result
  },

  rejectAdminProposal: async (
    id: string,
    reason: string
  ): Promise<AgentActionProposal> => {
    const response = await apiClient.post(`/agent/proposals/${id}/reject`, {
      reason,
    })
    return response.data?.result
  },

  listAdminAgentTraces: async (
    params?: ListAdminTracesParams
  ): Promise<ListAdminTracesResponse> => {
    const response = await apiClient.get('/admin/agent/traces', { params })
    const result = response.data?.result ?? {}
    return {
      traces: result.traces ?? [],
      total: result.total ?? 0,
      limit: result.limit ?? params?.limit ?? 20,
      offset: result.offset ?? params?.offset ?? 0,
    }
  },

  getAdminAgentTraceDetail: async (
    id: string
  ): Promise<GetAdminTraceDetailResponse> => {
    const response = await apiClient.get(`/admin/agent/traces/${id}`)
    const result = response.data?.result ?? {}
    return {
      trace: result.trace,
      spans: result.spans ?? [],
    }
  },
}

export const {
  listAdminAgentProposals,
  approveAdminProposal,
  rejectAdminProposal,
  listAdminAgentTraces,
  getAdminAgentTraceDetail,
} = adminAgentApi
