export interface Session { initialized: boolean; authenticated: boolean }
export interface Items<T> { items: T[] | null }
export interface Account {
  id: string; region: string; nickname?: string; uid?: string; note?: string
  access_token: string; enabled: boolean; status: string; expires_at?: string; plan?: string
  quota_remaining?: number; quota_total?: number; quota_unit?: string; quota_reset_at?: string
  last_used_at?: string; last_refresh_at?: string; last_error?: string
  requests: number; tokens?: number; concurrency: number; proxy_id?: string
}
export interface RequestLog {
  request_id: string; started_at: string; account_id: string; model: string; protocol: string
  status: number | string; result: string; duration_ms: number; ttft_ms?: number
  input_tokens?: number; output_tokens?: number; total_tokens?: number; cached_tokens?: number
  error?: string; error_message?: string
}
export interface Hour { hour: string; requests: number }
export interface Dashboard {
  accounts_available: number; accounts_total: number; concurrency: number
  quota_remaining?: number; quota_unit?: string; requests: number; input_tokens?: number
  output_tokens?: number; total_tokens?: number; success_rate?: number; average_ttft_ms?: number
  trend: Hour[] | null; models: { model: string; requests: number; total_tokens?: number }[] | null
  errors: RequestLog[] | null
}
export interface Model {
  id: string; name?: string; account_count: number; regions: string[] | null; max_input_tokens?: number
  max_output_tokens?: number; reasoning?: boolean; enabled: boolean; alias?: string
}
export interface Proxy { id: string; name: string; url: string }
export interface APIKey { id: string; prefix: string; note?: string; enabled: boolean; created_at: string }
export interface Settings {
  strategy: 'round_robin' | 'least_connections'; global_concurrency: number; account_concurrency: number
  request_timeout_seconds: number; refresh_interval_seconds: number; log_retention_days: number; global_proxy_id: string
}
export interface ResultCount { succeeded: number; failed: number }
export interface BatchResult extends ResultCount { items: { id: string; status: string; error?: string }[] | null }
export interface ImportResult extends ResultCount {
  items: { index: number; status: 'new' | 'update' | 'imported' | 'failed'; error?: string; account?: Partial<Account> }[] | null
}
export interface OAuthStart { id: string; auth_url: string; expires_at?: string }
export interface OAuthPoll { status: string; message?: string }
