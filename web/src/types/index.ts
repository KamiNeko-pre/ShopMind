export interface User {
  id: string
  email: string
  username: string
  role: string
  created_at: string
  updated_at: string
}

export interface AuthTokens {
  access_token: string
  refresh_token: string
}

export interface AuthResponse {
  user: User
  access_token: string
  refresh_token: string
}

export interface Pagination {
  page: number
  limit: number
  total: number
  total_pages: number
}

export interface PaginatedResponse<T> {
  items: T[]
  pagination: Pagination
}

export interface Category {
  id: string
  name: string
  slug: string
  description: string
  created_at: string
  updated_at: string
}

export interface Product {
  id: string
  name: string
  code: string
  description: string
  price: number
  stock_quantity: number
  reserved_quantity?: number
  images: string[]
  category_id: string
  category: Category
  average_rating: number
  review_count: number
  created_at: string
  updated_at: string
}

export interface Review {
  id: string
  product_id: string
  user_id: string
  user: User
  rating: number
  comment: string
  created_at: string
  updated_at: string
}

export interface CartLine {
  id: string
  cart_id: string
  product_id: string
  product: Product
  quantity: number
  created_at: string
  updated_at: string
}

export interface Cart {
  id: string
  user_id: string
  user: User
  lines: CartLine[]
  created_at: string
  updated_at: string
}

export type OrderStatus =
  | 'new'
  | 'pending_payment'
  | 'paid'
  | 'in-progress'
  | 'done'
  | 'cancelled'
  | 'payment_failed'

export interface OrderLine {
  id: string
  order_id?: string
  product_id: string
  product?: Product
  quantity: number
  price: number
  created_at?: string
  updated_at?: string
}

export interface OrderRefund {
  status: 'pending' | 'succeeded' | 'failed' | 'resolved'
  amount: number
  currency: string
  admin?: {
    id: string
    provider_refund_id?: string
    resolved_at?: string
    resolution_reference?: string
  }
}

export interface Order {
  id: string
  code: string
  user_id: string
  user?: {
    id: string
    email: string
  }
  coupon_code?: string
  shipping_address?: string
  note?: string
  status: OrderStatus
  refund?: OrderRefund
  total_price: number
  discount_amount?: number
  final_price?: number
  lines: OrderLine[]
  created_at: string
  updated_at: string
}

export interface Address {
  id: string
  user_id: string
  name: string
  phone: string
  street: string
  city: string
  country: string
  is_default: boolean
  created_at: string
  updated_at: string
}

export interface WishlistItem {
  id: string
  user_id: string
  product_id: string
  product: Product
  created_at: string
}

export interface Coupon {
  id: string
  code: string
  discount_type: 'fixed' | 'percentage'
  discount_value: number
  min_order_amount: number
  max_usage: number
  used_count: number
  expires_at: string
  created_at: string
  updated_at: string
}

export interface ApiError {
  error: string
  message?: string
}

// Request types
export interface LoginRequest {
  email: string
  password: string
}

export interface RegisterRequest {
  email: string
  password: string
  username?: string
}

export interface ChangePasswordRequest {
  password: string
  new_password: string
}

export interface CreateProductRequest {
  name: string
  description: string
  price: number
  stock_quantity: number
  images?: string[]
  category_id: string
}

export interface UpdateProductRequest extends Partial<CreateProductRequest> {}

export interface CreateCategoryRequest {
  name: string
  slug: string
  description: string
}

export interface UpdateCategoryRequest extends Partial<CreateCategoryRequest> {}

export interface CreateReviewRequest {
  rating: number
  comment: string
}

export interface UpdateReviewRequest extends Partial<CreateReviewRequest> {}

export interface AddToCartRequest {
  product_id: string
  quantity: number
}

export interface CreateOrderRequest {
  coupon_code?: string
  shipping_address?: string
  note?: string
  lines: Array<{
    product_id: string
    quantity: number
  }>
}

export interface CreateAddressRequest {
  name: string
  phone: string
  street: string
  city: string
  country: string
}

export interface UpdateAddressRequest extends Partial<CreateAddressRequest> {}

export interface CreateCouponRequest {
  code: string
  discount_type: 'fixed' | 'percentage'
  discount_value: number
  min_order_amount: number
  max_usage: number
  expires_at: string
}

export interface ProductsQueryParams {
  name?: string
  code?: string
  category_id?: string
  page?: number
  limit?: number
  order_by?: string
  order_desc?: boolean
}

// Agent types (aligned with internal/agent/model & internal/agent/loop)
export type AgentSessionScene = 'pre_purchase' | 'post_purchase' | 'general'
export type AgentSessionStatus = 'active' | 'waiting_approval' | 'completed'

export interface AgentSession {
  id: string
  created_at: string
  updated_at: string
  user_id: string
  role: string
  scene: AgentSessionScene
  status: AgentSessionStatus
  active_order_id?: string | null
}

export type AgentMessageRole = 'system' | 'user' | 'assistant' | 'tool'

export interface AgentMessage {
  id: string
  created_at: string
  session_id: string
  seq: number
  role: AgentMessageRole
  content: string
  tool_calls_json?: unknown
  tool_call_id?: string | null
  proposal_id?: string | null
}

export type AgentTraceStatus =
  | 'answered'
  | 'pending_approval'
  | 'blocked'
  | 'error'
  | 'max_steps'

export interface AgentTrace {
  id: string
  created_at: string
  session_id: string
  user_id: string
  request_text: string
  final_status: AgentTraceStatus
  total_steps: number
  prompt_tokens: number
  completion_tokens: number
  latency_ms: number
  model_used: string
  error_message?: string | null
}

export type AgentSpanType = 'llm' | 'tool' | 'rag' | 'solver' | 'guard' | 'hitl'
export type AgentSpanStatus =
  | 'ok'
  | 'schema_retry'
  | 'loop_broken'
  | 'error'
  | 'fallback'

export interface AgentSpan {
  id: string
  created_at: string
  trace_id: string
  step_no: number
  span_type: AgentSpanType
  name: string
  args_hash?: string | null
  status: AgentSpanStatus
  latency_ms: number
  tokens_in: number
  tokens_out: number
  detail_json: Record<string, unknown>
}

export type AgentProposalStatus =
  | 'pending_approval'
  | 'executed'
  | 'rejected'
  | 'expired'
  | 'conflicted'

export type AgentProposalActionType =
  | 'place_order'
  | 'refund_paid_order'
  | 'issue_compensation_coupon'

export type AgentProposalRequiredRole = 'customer' | 'admin'

export interface PlaceOrderLinePayload {
  product_id: string
  quantity: number
  unit_price?: number
  product_name?: string
}

export interface PlaceOrderPayload {
  lines: PlaceOrderLinePayload[]
  coupon_code?: string
  shipping_address?: string
  note?: string
}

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

export interface BundleLine {
  slot_name: string
  product_id: string
  code: string
  name: string
  category_id: string
  quantity: number
  unit_price: number
  line_total: number
  avg_rating: number
  available_stock: number
}

export interface BundleSolution {
  lines: BundleLine[]
  coupon_code?: string
  total_price: number
  discount_amount: number
  final_price: number
  free_shipping: boolean
  avg_rating: number
  savings_reason: string
  substituted_from_product_id?: string
  substituted_to_product_id?: string
}

export interface AgentActionProposal {
  id: string
  created_at: string
  updated_at: string
  session_id: string
  trace_id?: string | null
  actor_user_id: string
  required_role: AgentProposalRequiredRole
  action_type: AgentProposalActionType
  order_id?: string | null
  expected_order_status: string
  expected_order_updated_at?: string | null
  payload_json:
    | PlaceOrderPayload
    | RefundPaidOrderPayload
    | IssueCompCouponPayload
    | Record<string, unknown>
  dry_run_result_json: Omit<Partial<BundleSolution>, 'lines'> & {
    lines?: Array<PlaceOrderLinePayload | BundleLine>
  } & Record<string, unknown>
  status: AgentProposalStatus
  expires_at: string
  confirm_idempotency_key?: string | null
  confirmed_by?: string | null
  confirmed_at?: string | null
  rejected_reason?: string | null
  result_json?: Record<string, unknown> | null
  error_message?: string | null
}

export interface AgentSessionDetail {
  session: AgentSession
  messages: AgentMessage[]
  proposals: AgentActionProposal[]
}

export type AgentStreamEventType =
  | 'meta'
  | 'delta'
  | 'tool_call'
  | 'tool_result'
  | 'proposal'
  | 'replan'
  | 'done'
  | 'error'

export interface AgentStreamEvent {
  type: AgentStreamEventType
  step_no?: number
  delta?: string
  tool_call_id?: string
  tool_name?: string
  args_hash?: string
  content?: string
  proposal_id?: string
  proposal?: AgentActionProposal
  metadata?: Record<string, unknown>
  untrusted?: boolean
  final_status?: AgentTraceStatus | string
  error?: string
}

export interface ConfirmProposalResponse {
  proposal: AgentActionProposal
  replayed: boolean
  order?: Order
  payment_refund?: Record<string, unknown>
  coupon?: Coupon
}

export interface InsufficientStockConflictPayload {
  result?: {
    replan_proposal?: AgentActionProposal | null
    replan_solution?: BundleSolution | null
    replan_error?: string
  }
  replan_proposal?: AgentActionProposal | null
  error?: {
    code: string
    message: string
    details?: {
      product_id?: string
      requested?: number
      replan_error?: string
    }
  }
}


export interface OrdersQueryParams {
  code?: string
  status?: string
  refund_needs_action?: boolean
  page?: number
  limit?: number
}
