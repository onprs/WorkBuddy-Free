import { onScopeDispose, ref, shallowRef } from 'vue'

export const admin = '/admin/api'
export const sessionPath = '/admin/session'
export const sessionExpired = new EventTarget()

export function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : '操作未能完成。'
}

interface Options { method?: string; body?: unknown; signal?: AbortSignal }
async function request(path: string, { method = 'GET', body, signal }: Options = {}) {
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  let response: Response
  try {
    response = await fetch(path, {
      method, headers, signal, mode: 'same-origin', credentials: 'same-origin', cache: 'no-store',
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch (error) {
    if (signal?.aborted) throw error
    throw new Error('无法连接管理服务，请检查网关是否已启动。')
  }
  if (!response.ok) {
    const payload = await response.json().catch(() => undefined)
    if (response.status === 401 && path.startsWith(`${admin}/`)) sessionExpired.dispatchEvent(new Event('expired'))
    throw new Error(payload?.error?.message || `管理请求失败（HTTP ${response.status}）。`)
  }
  return response
}

export async function api<T = void>(path: string, options?: Options): Promise<T> {
  const response = await request(path, options)
  if (response.status === 204 || response.headers.get('Content-Length') === '0') return undefined as T
  const text = await response.text()
  if (!text) return undefined as T
  try { return JSON.parse(text) as T } catch { throw new Error('管理服务返回的内容不是有效 JSON。') }
}

export async function download(path: string, body: unknown, filename: string) {
  const response = await request(path, { method: 'POST', body })
  const blob = new Blob([await response.blob()], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  document.body.append(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

export function useResource<T>(load: (signal: AbortSignal) => Promise<T>) {
  const data = shallowRef<T>()
  const error = ref('')
  const loading = ref(false)
  let controller: AbortController | undefined
  let disposed = false
  async function reload() {
    if (disposed) return
    controller?.abort()
    const next = new AbortController()
    controller = next
    loading.value = true
    error.value = ''
    try {
      const result = await load(next.signal)
      if (!next.signal.aborted) data.value = result
    } catch (failure) {
      if (!next.signal.aborted) error.value = messageOf(failure)
    } finally {
      if (controller === next) loading.value = false
    }
  }
  onScopeDispose(() => { disposed = true; controller?.abort() })
  return { data, error, loading, reload }
}
