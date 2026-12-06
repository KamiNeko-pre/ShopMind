import { useCallback, useEffect, useRef, useState } from 'react'
import {
  Bot,
  ChevronDown,
  ChevronRight,
  Loader2,
  Send,
  Sparkles,
  Wrench,
  X,
} from 'lucide-react'
import { createAgentSession, streamAgentChat } from '@/api/agent'
import ProposalCard from '@/components/ProposalCard'
import type {
  AgentActionProposal,
  AgentSession,
  AgentSessionScene,
} from '@/types'

export interface OpenAgentDrawerOptions {
  scene?: AgentSessionScene
  initialPrompt?: string
  activeOrderId?: string
}

const OPEN_DRAWER_EVENT = 'goshop:open-agent-drawer'

export function openAgentDrawer(opts: OpenAgentDrawerOptions = {}): void {
  if (typeof window === 'undefined') return
  window.dispatchEvent(
    new CustomEvent<OpenAgentDrawerOptions>(OPEN_DRAWER_EVENT, { detail: opts })
  )
}

interface ChatMessageItem {
  id: string
  role: 'user' | 'assistant'
  content: string
}

interface ToolStepItem {
  id: string
  toolName: string
  status: 'running' | 'done'
  summary?: string
}

interface ProposalSlot {
  slotKey: string
  proposal: AgentActionProposal
}

export default function AgentDrawer() {
  const [isOpen, setIsOpen] = useState(false)
  const [scene, setScene] = useState<AgentSessionScene>('general')
  const [activeOrderId, setActiveOrderId] = useState<string | undefined>(
    undefined
  )
  const [session, setSession] = useState<AgentSession | null>(null)
  const [messages, setMessages] = useState<ChatMessageItem[]>([])
  const [streamingContent, setStreamingContent] = useState('')
  const [toolSteps, setToolSteps] = useState<ToolStepItem[]>([])
  const [toolsExpanded, setToolsExpanded] = useState(false)
  const [proposals, setProposals] = useState<ProposalSlot[]>([])
  const [input, setInput] = useState('')
  const [isStreaming, setIsStreaming] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const abortControllerRef = useRef<AbortController | null>(null)
  const messagesEndRef = useRef<HTMLDivElement | null>(null)

  const abortActiveStream = useCallback(() => {
    if (abortControllerRef.current) {
      abortControllerRef.current.abort()
      abortControllerRef.current = null
    }
  }, [])

  useEffect(() => {
    const handleOpen = (event: Event) => {
      const custom = event as CustomEvent<OpenAgentDrawerOptions>
      const detail = custom.detail || {}
      const nextScene = detail.scene || 'general'
      const nextOrderId = detail.activeOrderId

      if (
        nextScene !== scene ||
        nextOrderId !== activeOrderId
      ) {
        abortActiveStream()
        setIsStreaming(false)
        setSession(null)
        setMessages([])
        setProposals([])
        setToolSteps([])
        setStreamingContent('')
        setError(null)
      }

      setScene(nextScene)
      setActiveOrderId(nextOrderId)
      if (detail.initialPrompt) {
        setInput(detail.initialPrompt)
      }
      setIsOpen(true)
    }

    window.addEventListener(OPEN_DRAWER_EVENT, handleOpen)
    return () => {
      window.removeEventListener(OPEN_DRAWER_EVENT, handleOpen)
    }
  }, [abortActiveStream, activeOrderId, scene])

  useEffect(() => {
    return () => {
      abortActiveStream()
    }
  }, [abortActiveStream])

  useEffect(() => {
    messagesEndRef.current?.scrollIntoView({ behavior: 'smooth' })
  }, [messages, streamingContent, proposals])

  const handleClose = () => {
    abortActiveStream()
    setIsStreaming(false)
    setIsOpen(false)
  }

  const handleResetSession = () => {
    abortActiveStream()
    setIsStreaming(false)
    setSession(null)
    setMessages([])
    setProposals([])
    setToolSteps([])
    setStreamingContent('')
    setError(null)
  }

  const handleSend = async (e?: React.FormEvent) => {
    e?.preventDefault()
    const trimmed = input.trim()
    if (!trimmed || isStreaming) return

    setError(null)
    setInput('')
    setToolSteps([])
    setStreamingContent('')

    const userMsg: ChatMessageItem = {
      id: `user-${Date.now()}`,
      role: 'user',
      content: trimmed,
    }
    setMessages((prev) => [...prev, userMsg])

    abortActiveStream()
    const controller = new AbortController()
    abortControllerRef.current = controller
    setIsStreaming(true)

    let accumulated = ''

    try {
      let currentSession = session
      if (!currentSession) {
        currentSession = await createAgentSession(
          { scene, active_order_id: activeOrderId },
          controller.signal
        )
        if (controller.signal.aborted) return
        setSession(currentSession)
      }

      await streamAgentChat({
        sessionId: currentSession.id,
        message: trimmed,
        signal: controller.signal,
        onEvent: (ev) => {
          if (controller.signal.aborted) return
          if (ev.type === 'delta' && ev.delta) {
            accumulated += ev.delta
            setStreamingContent(accumulated)
          } else if (ev.type === 'tool_call') {
            setToolSteps((prev) => [
              ...prev,
              {
                id: ev.tool_call_id || `tool-${prev.length + 1}`,
                toolName: ev.tool_name || 'tool',
                status: 'running',
              },
            ])
          } else if (ev.type === 'tool_result') {
            setToolSteps((prev) =>
              prev.map((step) =>
                step.id === ev.tool_call_id || step.toolName === ev.tool_name
                  ? {
                      ...step,
                      status: 'done',
                      summary: ev.content?.slice(0, 120),
                    }
                  : step
              )
            )
          } else if (
            (ev.type === 'proposal' || ev.type === 'replan') &&
            ev.proposal
          ) {
            const incoming = ev.proposal
            setProposals((prev) => {
              const exists = prev.some((slot) => slot.proposal.id === incoming.id)
              return exists
                ? prev.map((slot) =>
                    slot.proposal.id === incoming.id
                      ? { ...slot, proposal: incoming }
                      : slot
                  )
                : [...prev, { slotKey: incoming.id, proposal: incoming }]
            })
          } else if (ev.type === 'done' && ev.content) {
            accumulated = ev.content
            setStreamingContent(accumulated)
          }
        },
      })

      if (controller.signal.aborted) return
      if (accumulated.trim()) {
        setMessages((prev) => [
          ...prev,
          {
            id: `assistant-${Date.now()}`,
            role: 'assistant',
            content: accumulated,
          },
        ])
      }
      setStreamingContent('')
    } catch (err) {
      if (controller.signal.aborted) {
        return
      }
      setStreamingContent('')
      setError(
        err instanceof Error ? err.message : 'Failed to communicate with agent.'
      )
    } finally {
      if (abortControllerRef.current === controller) {
        abortControllerRef.current = null
        setIsStreaming(false)
      }
    }
  }

  if (!isOpen) return null

  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/30 backdrop-blur-[1px]">
      <div
        role="dialog"
        aria-label="Shopping & Support Assistant"
        className="flex h-full w-full max-w-md flex-col bg-white shadow-2xl"
      >
        {/* Header */}
        <div className="flex items-center justify-between border-b border-gray-200 px-4 py-3.5">
          <div className="flex items-center gap-2.5">
            <div className="flex h-9 w-9 items-center justify-center rounded-xl bg-primary-100 text-primary-700">
              <Bot className="h-5 w-5" />
            </div>
            <div>
              <h2 className="text-sm font-bold text-gray-900">
                Shopping &amp; Support Assistant
              </h2>
              <p className="text-xs text-gray-500">交易凑单 · 售后助手</p>
            </div>
          </div>
          <div className="flex items-center gap-1.5">
            <button
              type="button"
              onClick={handleResetSession}
              className="rounded-lg px-2 py-1 text-xs font-medium text-gray-500 hover:bg-gray-100 hover:text-gray-700"
            >
              New Chat
            </button>
            <button
              type="button"
              onClick={handleClose}
              aria-label="Close assistant drawer"
              className="rounded-lg p-1.5 text-gray-400 hover:bg-gray-100 hover:text-gray-600"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
        </div>

        {/* Messages & Proposals */}
        <div className="flex-1 overflow-y-auto p-4 space-y-4 bg-gray-50/60">
          {messages.length === 0 && !streamingContent && proposals.length === 0 && (
            <div className="rounded-xl border border-dashed border-gray-200 bg-white p-4 text-xs text-gray-500 space-y-2">
              <div className="flex items-center gap-1.5 font-semibold text-gray-700">
                <Sparkles className="h-4 w-4 text-primary-600" />
                How can I help you today?
              </div>
              <p>
                Ask me to build an optimal bundle within your budget with coupons,
                or help with post-purchase refunds and price protection.
              </p>
            </div>
          )}

          {messages.map((msg) => (
            <div
              key={msg.id}
              className={`flex ${
                msg.role === 'user' ? 'justify-end' : 'justify-start'
              }`}
            >
              <div
                className={`max-w-[85%] rounded-2xl px-3.5 py-2.5 text-sm whitespace-pre-wrap ${
                  msg.role === 'user'
                    ? 'bg-primary-600 text-white'
                    : 'bg-white border border-gray-200 text-gray-800 shadow-sm'
                }`}
              >
                {msg.content}
              </div>
            </div>
          ))}

          {toolSteps.length > 0 && (
            <div className="rounded-xl border border-gray-200 bg-white px-3 py-2 text-xs">
              <button
                type="button"
                onClick={() => setToolsExpanded((prev) => !prev)}
                className="flex w-full items-center justify-between text-gray-600 font-medium"
              >
                <span className="inline-flex items-center gap-1.5">
                  <Wrench className="h-3.5 w-3.5 text-primary-600" />
                  Tool calls ({toolSteps.length})
                </span>
                {toolsExpanded ? (
                  <ChevronDown className="h-4 w-4" />
                ) : (
                  <ChevronRight className="h-4 w-4" />
                )}
              </button>
              {toolsExpanded && (
                <ul className="mt-2 space-y-1 border-t border-gray-100 pt-2 text-[11px] text-gray-500">
                  {toolSteps.map((step) => (
                    <li key={step.id} className="flex items-center justify-between">
                      <span className="font-mono">{step.toolName}</span>
                      <span>{step.status === 'done' ? 'done' : 'running...'}</span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}

          {streamingContent && (
            <div className="flex justify-start">
              <div className="max-w-[85%] rounded-2xl bg-white border border-gray-200 px-3.5 py-2.5 text-sm text-gray-800 shadow-sm whitespace-pre-wrap">
                {streamingContent}
              </div>
            </div>
          )}

          {proposals.map(({ slotKey, proposal }) => (
            <ProposalCard
              key={slotKey}
              proposal={proposal}
              onReplaced={(oldId, nextProposal) => {
                setProposals((prev) =>
                  prev.map((slot) =>
                    slot.proposal.id === oldId
                      ? { ...slot, proposal: nextProposal }
                      : slot
                  )
                )
              }}
              onConfirmed={(res) => {
                setProposals((prev) =>
                  prev.map((slot) =>
                    slot.proposal.id === res.proposal.id
                      ? { ...slot, proposal: res.proposal }
                      : slot
                  )
                )
              }}
              onRejected={(updated) => {
                setProposals((prev) =>
                  prev.map((slot) =>
                    slot.proposal.id === updated.id
                      ? { ...slot, proposal: updated }
                      : slot
                  )
                )
              }}
            />
          ))}

          {error && (
            <div className="rounded-xl border border-red-200 bg-red-50 p-3 text-xs text-red-700">
              {error}
            </div>
          )}

          <div ref={messagesEndRef} />
        </div>

        {/* Input */}
        <form
          onSubmit={handleSend}
          className="border-t border-gray-200 bg-white p-3 flex items-end gap-2"
        >
          <textarea
            rows={2}
            value={input}
            onChange={(e) => setInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !e.shiftKey) {
                e.preventDefault()
                void handleSend()
              }
            }}
            placeholder="Describe your budget, desired items, or order issue..."
            className="flex-1 resize-none rounded-xl border border-gray-300 px-3 py-2 text-sm focus:border-primary-500 focus:outline-none focus:ring-1 focus:ring-primary-500"
          />
          <button
            type="submit"
            disabled={isStreaming || !input.trim()}
            aria-label="Send message"
            className="inline-flex h-10 w-10 items-center justify-center rounded-xl bg-primary-600 text-white hover:bg-primary-700 disabled:opacity-50 transition-colors"
          >
            {isStreaming ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <Send className="h-4 w-4" />
            )}
          </button>
        </form>
      </div>
    </div>
  )
}
