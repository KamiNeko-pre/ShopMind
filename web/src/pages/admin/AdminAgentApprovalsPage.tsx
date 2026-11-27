import {
  AlertTriangle,
  CheckCircle2,
  Clock,
  ExternalLink,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  X,
  XCircle,
} from 'lucide-react'
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import toast from 'react-hot-toast'
import {
  type AgentActionProposal,
  type AgentSpan,
  type AgentTrace,
  type IssueCompCouponPayload,
  type RefundPaidOrderPayload,
  approveAdminProposal,
  getAdminAgentTraceDetail,
  listAdminAgentProposals,
  listAdminAgentTraces,
  rejectAdminProposal,
} from '@/api/adminAgent'
import LoadingSpinner from '@/components/LoadingSpinner'

type ActiveTab = 'proposals' | 'traces'

interface ConflictBanner {
  code: string
  message: string
  proposalId: string
}

const PROPOSAL_STATUS_OPTIONS = [
  { value: 'pending_approval', label: 'Pending Approval' },
  { value: 'executed', label: 'Executed' },
  { value: 'rejected', label: 'Rejected' },
  { value: 'conflicted', label: 'Conflicted' },
  { value: 'expired', label: 'Expired' },
  { value: 'all', label: 'All Statuses' },
]

function generateIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID()
  }
  return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
    const r = (Math.random() * 16) | 0
    const v = c === 'x' ? r : (r & 0x3) | 0x8
    return v.toString(16)
  })
}

function extractApiError(err: unknown): { status?: number; code?: string; message: string } {
  const axiosErr = err as {
    response?: {
      status?: number
      data?: {
        error?: { code?: string; message?: string } | string
        code?: string
        message?: string
      }
    }
    message?: string
  }
  const status = axiosErr?.response?.status
  const data = axiosErr?.response?.data
  if (data?.error && typeof data.error === 'object') {
    return {
      status,
      code: data.error.code,
      message: data.error.message || axiosErr.message || 'Request failed',
    }
  }
  return {
    status,
    code: data?.code,
    message:
      (typeof data?.error === 'string' ? data.error : undefined) ||
      data?.message ||
      axiosErr?.message ||
      'Request failed',
  }
}

function getProposalStatusBadge(status: string): string {
  switch (status) {
    case 'pending_approval':
      return 'badge-warning'
    case 'executed':
      return 'badge-success'
    case 'rejected':
      return 'badge-danger'
    case 'conflicted':
      return 'badge bg-orange-100 text-orange-800'
    case 'expired':
      return 'badge-default'
    default:
      return 'badge-default'
  }
}

function getTraceStatusBadge(status: string): string {
  switch (status) {
    case 'answered':
      return 'badge-success'
    case 'pending_approval':
      return 'badge-warning'
    case 'blocked':
      return 'badge bg-orange-100 text-orange-800'
    case 'error':
    case 'max_steps':
      return 'badge-danger'
    default:
      return 'badge-default'
  }
}

function getSpanTypeBadge(spanType: string): string {
  switch (spanType) {
    case 'llm':
      return 'bg-indigo-100 text-indigo-800'
    case 'tool':
      return 'bg-blue-100 text-blue-800'
    case 'rag':
      return 'bg-emerald-100 text-emerald-800'
    case 'solver':
      return 'bg-purple-100 text-purple-800'
    case 'guard':
      return 'bg-amber-100 text-amber-800'
    case 'hitl':
      return 'bg-rose-100 text-rose-800'
    default:
      return 'bg-gray-100 text-gray-800'
  }
}

function getSpanStatusBadge(status: string): string {
  switch (status) {
    case 'ok':
      return 'text-green-700 bg-green-50'
    case 'schema_retry':
    case 'fallback':
      return 'text-amber-700 bg-amber-50'
    case 'loop_broken':
    case 'error':
      return 'text-red-700 bg-red-50'
    default:
      return 'text-gray-700 bg-gray-100'
  }
}

function getActionLabel(actionType: string): string {
  switch (actionType) {
    case 'refund_paid_order':
      return 'Refund Paid Order'
    case 'issue_compensation_coupon':
      return 'Compensation Coupon'
    case 'place_order':
      return 'Place Order'
    default:
      return actionType
  }
}

function getExternalSourceLabel(source?: string): string {
  switch (source) {
    case 'gorelay_replay':
      return 'GoRelay Replay'
    case 'offline_snapshot':
      return 'Offline Snapshot'
    default:
      return source || 'External Ref'
  }
}

function isSafeHttpUrl(url?: string): boolean {
  if (!url) return false
  return url.startsWith('http://') || url.startsWith('https://')
}

function renderProposalFinancialSummary(proposal: AgentActionProposal) {
  const payload = (proposal.payload_json || {}) as Record<string, unknown>
  const dryRun = (proposal.dry_run_result_json || {}) as Record<string, unknown>

  if (proposal.action_type === 'refund_paid_order') {
    const p = payload as unknown as RefundPaidOrderPayload
    const amount =
      typeof p.refund_amount === 'number'
        ? p.refund_amount
        : typeof dryRun.refund_amount === 'number'
          ? dryRun.refund_amount
          : null
    return (
      <div>
        <span className="font-semibold text-gray-900">
          {amount !== null ? `$${amount.toFixed(2)}` : '—'}
        </span>
        <span className="block text-xs text-gray-500">Refund Amount</span>
      </div>
    )
  }

  if (proposal.action_type === 'issue_compensation_coupon') {
    const p = payload as unknown as IssueCompCouponPayload
    const val = typeof p.discount_value === 'number' ? p.discount_value : null
    const isPercent = p.discount_type === 'percent' || p.discount_type === 'percentage'
    const formatted =
      val !== null ? (isPercent ? `${val}% OFF` : `$${val.toFixed(2)} OFF`) : '—'
    return (
      <div>
        <span className="font-semibold text-gray-900">{formatted}</span>
        {typeof p.min_order_amount === 'number' && p.min_order_amount > 0 && (
          <span className="block text-xs text-gray-500">
            Min ${p.min_order_amount.toFixed(2)}
          </span>
        )}
      </div>
    )
  }

  return <span className="text-gray-500">—</span>
}

function extractSpanAnnotations(detail: Record<string, unknown> | undefined) {
  if (!detail) return []
  const badges: Array<{ label: string; tone: 'info' | 'warn' }> = []

  const scoreKeys = ['rrf_score', 'rag_score', 'score', 'top_score']
  for (const key of scoreKeys) {
    if (typeof detail[key] === 'number') {
      badges.push({
        label: `RAG ${key}: ${(detail[key] as number).toFixed(3)}`,
        tone: 'info',
      })
      break
    }
  }

  if (
    detail.untrusted === true ||
    detail.untrusted_content === true ||
    detail.injection_isolated === true
  ) {
    badges.push({ label: 'Untrusted / Injection Isolated', tone: 'warn' })
  }
  if (detail.prompt_injection_detected === true || detail.blocked === true) {
    badges.push({ label: 'Prompt Injection Blocked', tone: 'warn' })
  }
  const metadata =
    detail.metadata && typeof detail.metadata === 'object'
      ? (detail.metadata as Record<string, unknown>)
      : undefined
  const externalSource =
    (typeof metadata?.source === 'string' && metadata.source) ||
    (typeof detail.external_source === 'string' && detail.external_source) ||
    undefined
  if (externalSource) {
    badges.push({
      label: `Source: ${getExternalSourceLabel(externalSource)}`,
      tone: 'info',
    })
  }
  return badges
}

export default function AdminAgentApprovalsPage() {
  const queryClient = useQueryClient()
  const [activeTab, setActiveTab] = useState<ActiveTab>('proposals')
  const [statusFilter, setStatusFilter] = useState<string>('pending_approval')
  const [conflictBanner, setConflictBanner] = useState<ConflictBanner | null>(null)
  const [rejectingId, setRejectingId] = useState<string | null>(null)
  const [rejectReason, setRejectReason] = useState<string>('')
  const [selectedTraceId, setSelectedTraceId] = useState<string | null>(null)

  const proposalsQuery = useQuery({
    queryKey: ['admin-agent-proposals', statusFilter],
    queryFn: () => listAdminAgentProposals({ status: statusFilter, limit: 50, offset: 0 }),
    enabled: activeTab === 'proposals',
  })

  const tracesQuery = useQuery({
    queryKey: ['admin-agent-traces'],
    queryFn: () => listAdminAgentTraces({ limit: 50, offset: 0 }),
    enabled: activeTab === 'traces',
  })

  const traceDetailQuery = useQuery({
    queryKey: ['admin-agent-trace-detail', selectedTraceId],
    queryFn: () => getAdminAgentTraceDetail(selectedTraceId!),
    enabled: activeTab === 'traces' && Boolean(selectedTraceId),
  })

  const handleProposalConflictOrError = (err: unknown, proposalId: string, fallbackMsg: string) => {
    const parsed = extractApiError(err)
    if (
      parsed.status === 409 ||
      parsed.code === 'ORDER_STATE_DRIFTED' ||
      parsed.code === 'PROPOSAL_EXPIRED' ||
      parsed.code === 'PROPOSAL_CONFLICT'
    ) {
      setConflictBanner({
        code: parsed.code || 'CONFLICT',
        message: parsed.message,
        proposalId,
      })
      queryClient.invalidateQueries({ queryKey: ['admin-agent-proposals'] })
      toast.error(`${parsed.code || 'Conflict'}: ${parsed.message}`)
      return
    }
    toast.error(parsed.message || fallbackMsg)
  }

  const approveMutation = useMutation({
    mutationFn: ({ id, idempotencyKey }: { id: string; idempotencyKey: string }) =>
      approveAdminProposal(id, idempotencyKey),
    onSuccess: (_res, variables) => {
      setConflictBanner((prev) => (prev?.proposalId === variables.id ? null : prev))
      queryClient.invalidateQueries({ queryKey: ['admin-agent-proposals'] })
      toast.success('Proposal approved and executed')
    },
    onError: (err, variables) => {
      handleProposalConflictOrError(err, variables.id, 'Failed to approve proposal')
    },
  })

  const rejectMutation = useMutation({
    mutationFn: ({ id, reason }: { id: string; reason: string }) =>
      rejectAdminProposal(id, reason),
    onSuccess: (_res, variables) => {
      setRejectingId(null)
      setRejectReason('')
      setConflictBanner((prev) => (prev?.proposalId === variables.id ? null : prev))
      queryClient.invalidateQueries({ queryKey: ['admin-agent-proposals'] })
      toast.success('Proposal rejected')
    },
    onError: (err, variables) => {
      handleProposalConflictOrError(err, variables.id, 'Failed to reject proposal')
    },
  })

  const handleApprove = (proposalId: string) => {
    const idempotencyKey = generateIdempotencyKey()
    approveMutation.mutate({ id: proposalId, idempotencyKey })
  }

  const handleRejectSubmit = (proposalId: string) => {
    const trimmed = rejectReason.trim()
    if (!trimmed) {
      toast.error('Please enter a rejection reason')
      return
    }
    rejectMutation.mutate({ id: proposalId, reason: trimmed })
  }

  const proposals = proposalsQuery.data?.proposals ?? []
  const traces = tracesQuery.data?.traces ?? []
  const sortedSpans: AgentSpan[] = [...(traceDetailQuery.data?.spans ?? [])].sort(
    (a, b) => a.step_no - b.step_no
  )
  const selectedTrace: AgentTrace | undefined = traceDetailQuery.data?.trace

  return (
    <div>
      {/* Header */}
      <div className="flex items-center justify-between mb-6">
        <div className="flex items-center gap-3">
          <div className="p-2 rounded-lg bg-primary-50 text-primary-600">
            <ShieldCheck className="h-6 w-6" />
          </div>
          <div>
            <h1 className="text-2xl font-bold text-gray-900">Agent Approvals &amp; Traces</h1>
            <p className="text-sm text-gray-500">
              Review high-risk post-purchase agent proposals and inspect read-only execution traces
            </p>
          </div>
        </div>
      </div>

      {/* Tabs */}
      <div className="flex items-center gap-2 border-b border-gray-200 mb-5">
        <button
          type="button"
          onClick={() => setActiveTab('proposals')}
          className={`px-4 py-2.5 text-sm font-medium border-b-2 transition-colors ${
            activeTab === 'proposals'
              ? 'border-primary-600 text-primary-700'
              : 'border-transparent text-gray-500 hover:text-gray-800'
          }`}
        >
          Pending Risk Proposals
        </button>
        <button
          type="button"
          onClick={() => setActiveTab('traces')}
          className={`px-4 py-2.5 text-sm font-medium border-b-2 transition-colors ${
            activeTab === 'traces'
              ? 'border-primary-600 text-primary-700'
              : 'border-transparent text-gray-500 hover:text-gray-800'
          }`}
        >
          Read-Only Trace Waterfall
        </button>
      </div>

      {/* Tab 1: Pending Risk Proposals */}
      {activeTab === 'proposals' && (
        <div>
          {conflictBanner && (
            <div
              role="alert"
              className="mb-4 flex items-start justify-between gap-3 rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-900"
            >
              <div className="flex items-start gap-2.5">
                <AlertTriangle className="h-5 w-5 text-red-600 flex-shrink-0 mt-0.5" />
                <div>
                  <p className="font-semibold">
                    Conflict Detected ({conflictBanner.code})
                  </p>
                  <p className="text-red-700 mt-0.5">
                    {conflictBanner.message} — Proposal list has been refreshed to reflect current order state.
                  </p>
                </div>
              </div>
              <button
                type="button"
                aria-label="Dismiss conflict alert"
                onClick={() => setConflictBanner(null)}
                className="text-red-500 hover:text-red-700"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
          )}

          {/* Filter Bar */}
          <div className="flex items-center justify-between gap-3 mb-4">
            <div className="flex items-center gap-2">
              <label htmlFor="proposal-status-filter" className="text-sm font-medium text-gray-700">
                Status:
              </label>
              <select
                id="proposal-status-filter"
                value={statusFilter}
                onChange={(e) => setStatusFilter(e.target.value)}
                className="input w-48"
              >
                {PROPOSAL_STATUS_OPTIONS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>
            <button
              type="button"
              onClick={() => proposalsQuery.refetch()}
              className="btn-secondary text-sm"
            >
              <RefreshCw className="h-4 w-4" />
              Refresh
            </button>
          </div>

          {proposalsQuery.isLoading ? (
            <LoadingSpinner className="py-16" />
          ) : proposalsQuery.isError ? (
            <div className="bg-white rounded-xl border border-red-100 p-8 text-center text-red-600">
              Failed to load proposals. Please retry.
            </div>
          ) : proposals.length === 0 ? (
            <div className="bg-white rounded-xl border border-gray-100 p-12 text-center text-gray-500">
              <p className="font-medium">No proposals found for status &ldquo;{statusFilter}&rdquo;</p>
            </div>
          ) : (
            <div className="bg-white rounded-xl border border-gray-100 overflow-hidden">
              <table className="w-full text-sm">
                <thead>
                  <tr className="border-b border-gray-100 bg-gray-50">
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Proposal</th>
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Order &amp; Buyer</th>
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Order Snapshot</th>
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Amount / Benefit</th>
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Agent Reason &amp; Evidence</th>
                    <th className="text-left px-4 py-3 font-semibold text-gray-600">Status</th>
                    <th className="text-right px-4 py-3 font-semibold text-gray-600">Actions</th>
                  </tr>
                </thead>
                <tbody>
                  {proposals.map((proposal) => {
                    const payload = (proposal.payload_json || {}) as Record<string, unknown>
                    const orderCode = typeof payload.order_code === 'string' ? payload.order_code : undefined
                    const reason = typeof payload.reason === 'string' ? payload.reason : undefined
                    const externalUrl =
                      typeof payload.external_url === 'string' ? payload.external_url : undefined
                    const externalSource =
                      typeof payload.external_source === 'string' ? payload.external_source : undefined
                    const externalPrice =
                      typeof payload.external_price === 'number' ? payload.external_price : undefined
                    const evidenceId =
                      typeof payload.evidence_id === 'string' ? payload.evidence_id : undefined
                    const isPending = proposal.status === 'pending_approval'
                    const isRejecting = rejectingId === proposal.id

                    return (
                      <tr
                        key={proposal.id}
                        className="border-b border-gray-50 hover:bg-gray-50/70 align-top"
                      >
                        <td className="px-4 py-3">
                          <div className="font-mono text-xs text-gray-700" title={proposal.id}>
                            {proposal.id}
                          </div>
                          <span className="mt-1 inline-block badge-info">
                            {getActionLabel(proposal.action_type)}
                          </span>
                        </td>
                        <td className="px-4 py-3">
                          <div className="font-mono text-xs text-gray-900">
                            {proposal.order_id || '—'}
                          </div>
                          {orderCode && (
                            <div className="text-xs text-gray-500">#{orderCode}</div>
                          )}
                          <div className="text-xs text-gray-500 mt-1">
                            Buyer: <span className="font-mono">{proposal.actor_user_id}</span>
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <span className="badge-default">
                            {proposal.expected_order_status || '—'}
                          </span>
                        </td>
                        <td className="px-4 py-3">
                          {renderProposalFinancialSummary(proposal)}
                        </td>
                        <td className="px-4 py-3 max-w-xs">
                          <p className="text-gray-800 text-xs leading-relaxed">
                            {reason || 'No reason provided'}
                          </p>
                          {(externalSource || externalUrl || externalPrice !== undefined || evidenceId) && (
                            <div className="mt-1.5 flex flex-wrap items-center gap-1.5 text-xs">
                              {externalSource && (
                                <span className="badge bg-purple-100 text-purple-800">
                                  {getExternalSourceLabel(externalSource)}
                                </span>
                              )}
                              {externalPrice !== undefined && (
                                <span className="text-gray-600">
                                  Ext: ${externalPrice.toFixed(2)}
                                </span>
                              )}
                              {isSafeHttpUrl(externalUrl) && (
                                <a
                                  href={externalUrl}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  className="inline-flex items-center gap-1 text-primary-600 hover:underline"
                                >
                                  Source
                                  <ExternalLink className="h-3 w-3" />
                                </a>
                              )}
                              {evidenceId && (
                                <span className="font-mono text-gray-400">
                                  ref:{evidenceId}
                                </span>
                              )}
                            </div>
                          )}
                          {proposal.rejected_reason && (
                            <p className="mt-1 text-xs text-red-600">
                              Rejected: {proposal.rejected_reason}
                            </p>
                          )}
                        </td>
                        <td className="px-4 py-3">
                          <span className={getProposalStatusBadge(proposal.status)}>
                            {proposal.status}
                          </span>
                        </td>
                        <td className="px-4 py-3 text-right">
                          {isPending ? (
                            <div className="flex flex-col items-end gap-2">
                              <div className="flex items-center gap-2">
                                <button
                                  type="button"
                                  onClick={() => handleApprove(proposal.id)}
                                  disabled={approveMutation.isPending || rejectMutation.isPending}
                                  className="btn-primary text-xs px-3 py-1.5"
                                >
                                  <CheckCircle2 className="h-3.5 w-3.5" />
                                  Approve &amp; Execute
                                </button>
                                <button
                                  type="button"
                                  onClick={() => {
                                    setRejectingId(isRejecting ? null : proposal.id)
                                    setRejectReason('')
                                  }}
                                  disabled={approveMutation.isPending || rejectMutation.isPending}
                                  className="btn-danger text-xs px-3 py-1.5"
                                >
                                  <XCircle className="h-3.5 w-3.5" />
                                  Reject
                                </button>
                              </div>
                              {isRejecting && (
                                <div className="w-64 p-2.5 bg-gray-50 border border-gray-200 rounded-lg text-left">
                                  <label
                                    htmlFor={`reject-reason-${proposal.id}`}
                                    className="block text-xs font-medium text-gray-700 mb-1"
                                  >
                                    Rejection Reason
                                  </label>
                                  <input
                                    id={`reject-reason-${proposal.id}`}
                                    type="text"
                                    value={rejectReason}
                                    onChange={(e) => setRejectReason(e.target.value)}
                                    placeholder="Enter reason for rejection..."
                                    className="input text-xs py-1.5 mb-2"
                                  />
                                  <div className="flex justify-end gap-1.5">
                                    <button
                                      type="button"
                                      onClick={() => {
                                        setRejectingId(null)
                                        setRejectReason('')
                                      }}
                                      className="btn-secondary text-xs px-2.5 py-1"
                                    >
                                      Cancel
                                    </button>
                                    <button
                                      type="button"
                                      onClick={() => handleRejectSubmit(proposal.id)}
                                      disabled={rejectMutation.isPending}
                                      className="btn-danger text-xs px-2.5 py-1"
                                    >
                                      Confirm Reject
                                    </button>
                                  </div>
                                </div>
                              )}
                            </div>
                          ) : (
                            <span className="text-xs text-gray-400">
                              {proposal.confirmed_at
                                ? `Confirmed ${new Date(proposal.confirmed_at).toLocaleString()}`
                                : 'No actions'}
                            </span>
                          )}
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}

      {/* Tab 2: Read-Only Trace Waterfall */}
      {activeTab === 'traces' && (
        <div className="grid grid-cols-1 lg:grid-cols-12 gap-5">
          {/* Trace List */}
          <div className={selectedTraceId ? 'lg:col-span-6' : 'lg:col-span-12'}>
            <div className="flex items-center justify-between mb-3">
              <span className="text-sm text-gray-500">
                {tracesQuery.data ? `${tracesQuery.data.total} total traces` : 'Execution traces'}
              </span>
              <button
                type="button"
                onClick={() => tracesQuery.refetch()}
                className="btn-secondary text-sm"
              >
                <RefreshCw className="h-4 w-4" />
                Refresh
              </button>
            </div>

            {tracesQuery.isLoading ? (
              <LoadingSpinner className="py-16" />
            ) : traces.length === 0 ? (
              <div className="bg-white rounded-xl border border-gray-100 p-12 text-center text-gray-500">
                No agent traces recorded yet.
              </div>
            ) : (
              <div className="bg-white rounded-xl border border-gray-100 overflow-hidden">
                <table className="w-full text-sm">
                  <thead>
                    <tr className="border-b border-gray-100 bg-gray-50">
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Status</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Request</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Steps</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Tokens (In/Out)</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Latency</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Model</th>
                      <th className="text-left px-4 py-3 font-semibold text-gray-600">Created</th>
                    </tr>
                  </thead>
                  <tbody>
                    {traces.map((trace) => {
                      const isSelected = selectedTraceId === trace.id
                      return (
                        <tr
                          key={trace.id}
                          onClick={() => setSelectedTraceId(trace.id)}
                          className={`border-b border-gray-50 cursor-pointer transition-colors ${
                            isSelected ? 'bg-primary-50/70' : 'hover:bg-gray-50'
                          }`}
                        >
                          <td className="px-4 py-3">
                            <span className={getTraceStatusBadge(trace.final_status)}>
                              {trace.final_status}
                            </span>
                          </td>
                          <td className="px-4 py-3 max-w-xs truncate text-gray-800" title={trace.request_text}>
                            {trace.request_text || '—'}
                          </td>
                          <td className="px-4 py-3 text-gray-700">{trace.total_steps}</td>
                          <td className="px-4 py-3 font-mono text-xs text-gray-600">
                            {trace.prompt_tokens} / {trace.completion_tokens}
                          </td>
                          <td className="px-4 py-3 text-gray-700">{trace.latency_ms} ms</td>
                          <td className="px-4 py-3 font-mono text-xs text-gray-600">
                            {trace.model_used || '—'}
                          </td>
                          <td className="px-4 py-3 text-xs text-gray-500">
                            {new Date(trace.created_at).toLocaleString()}
                          </td>
                        </tr>
                      )
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </div>

          {/* Right-side Trace Waterfall Drawer */}
          {selectedTraceId && (
            <aside
              aria-label="Trace Waterfall Detail"
              className="lg:col-span-6 bg-white rounded-xl border border-gray-200 p-5 h-fit"
            >
              <div className="flex items-start justify-between border-b border-gray-100 pb-3 mb-4">
                <div>
                  <h2 className="text-base font-semibold text-gray-900">
                    Trace Span Waterfall
                  </h2>
                  <p className="font-mono text-xs text-gray-500 mt-0.5">{selectedTraceId}</p>
                </div>
                <button
                  type="button"
                  aria-label="Close trace detail"
                  onClick={() => setSelectedTraceId(null)}
                  className="text-gray-400 hover:text-gray-700"
                >
                  <X className="h-5 w-5" />
                </button>
              </div>

              {traceDetailQuery.isLoading ? (
                <LoadingSpinner className="py-12" />
              ) : traceDetailQuery.isError ? (
                <div className="text-sm text-red-600 py-6 text-center">
                  Failed to load trace spans.
                </div>
              ) : (
                <div>
                  {selectedTrace && (
                    <div className="mb-4 rounded-lg bg-gray-50 p-3 text-xs space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className={getTraceStatusBadge(selectedTrace.final_status)}>
                          {selectedTrace.final_status}
                        </span>
                        <span className="text-gray-600">Model: {selectedTrace.model_used || '—'}</span>
                        <span className="text-gray-600">Latency: {selectedTrace.latency_ms} ms</span>
                        <span className="text-gray-600">
                          Tokens: {selectedTrace.prompt_tokens}/{selectedTrace.completion_tokens}
                        </span>
                      </div>
                      <p className="text-gray-800 pt-1">{selectedTrace.request_text}</p>
                      {selectedTrace.error_message && (
                        <p className="text-red-600">Error: {selectedTrace.error_message}</p>
                      )}
                    </div>
                  )}

                  {sortedSpans.length === 0 ? (
                    <p className="text-sm text-gray-500 py-4 text-center">
                      No spans recorded for this trace.
                    </p>
                  ) : (
                    <ol className="space-y-3">
                      {sortedSpans.map((span) => {
                        const annotations = extractSpanAnnotations(span.detail_json)
                        return (
                          <li
                            key={span.id}
                            className="rounded-lg border border-gray-100 p-3 bg-white shadow-sm"
                          >
                            <div className="flex items-center justify-between gap-2">
                              <div className="flex items-center gap-2">
                                <span className="font-mono text-xs font-semibold text-gray-500">
                                  #{span.step_no}
                                </span>
                                <span className={`badge ${getSpanTypeBadge(span.span_type)}`}>
                                  {span.span_type}
                                </span>
                                <span className="font-medium text-sm text-gray-900">
                                  {span.name}
                                </span>
                              </div>
                              <div className="flex items-center gap-2 text-xs">
                                <span className={`px-2 py-0.5 rounded font-medium ${getSpanStatusBadge(span.status)}`}>
                                  {span.status}
                                </span>
                                <span className="inline-flex items-center gap-1 text-gray-500">
                                  <Clock className="h-3 w-3" />
                                  {span.latency_ms} ms
                                </span>
                              </div>
                            </div>

                            <div className="mt-2 flex flex-wrap items-center gap-2 text-xs">
                              {span.args_hash && (
                                <span className="font-mono bg-gray-100 text-gray-700 px-2 py-0.5 rounded">
                                  args_hash: {span.args_hash}
                                </span>
                              )}
                              {(span.tokens_in > 0 || span.tokens_out > 0) && (
                                <span className="text-gray-500">
                                  tokens: {span.tokens_in} in / {span.tokens_out} out
                                </span>
                              )}
                              {annotations.map((ann, idx) => (
                                <span
                                  key={idx}
                                  className={`inline-flex items-center gap-1 px-2 py-0.5 rounded font-medium ${
                                    ann.tone === 'warn'
                                      ? 'bg-amber-100 text-amber-900'
                                      : 'bg-emerald-50 text-emerald-800'
                                  }`}
                                >
                                  {ann.tone === 'warn' && <ShieldAlert className="h-3 w-3" />}
                                  {ann.label}
                                </span>
                              ))}
                            </div>

                            <details className="mt-2">
                              <summary className="cursor-pointer text-xs text-primary-600 hover:underline">
                                Detail JSON
                              </summary>
                              <pre className="mt-1.5 max-h-48 overflow-auto rounded bg-gray-900 p-2.5 text-xs text-gray-100">
                                {JSON.stringify(span.detail_json ?? {}, null, 2)}
                              </pre>
                            </details>
                          </li>
                        )
                      })}
                    </ol>
                  )}
                </div>
              )}
            </aside>
          )}
        </div>
      )}
    </div>
  )
}
