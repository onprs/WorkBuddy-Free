import type { RequestLog } from './contracts'

const formatter = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 })
const dateFormatter = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
})

export function num(value?: number | null): string {
  return typeof value === 'number' && Number.isFinite(value) ? formatter.format(value) : '—'
}
export function date(value?: string): string {
  if (!value || value.startsWith('0001-01-01')) return '—'
  const d = new Date(value)
  return Number.isNaN(d.getTime()) ? value : dateFormatter.format(d)
}
export function duration(value?: number): string { return value == null ? '—' : `${num(value)} ms` }
export function amount(value?: number, unit?: string): string { return value == null ? '—' : [num(value), unit].filter(Boolean).join(' ') }
export function region(value?: string): string { return value === 'cn' ? '中国区' : value === 'intl' ? '国际区' : value || '—' }
export function maskProxy(value?: string): string {
  if (!value) return '—'
  try { return `${new URL(value).protocol}//••••••` } catch { return '••••••' }
}
export function logError(log: RequestLog): string { return log.error_message || log.error || '' }
export function logFailed(log: RequestLog): boolean {
  const value = typeof log.status === 'number' ? log.status : Number(log.status)
  return Number.isFinite(value) && value >= 400
}
