<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { NButton, NDatePicker, NInput, NPagination, NSelect } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, useResource } from '../lib/api'
import type { Account, Items, RequestLog } from '../lib/contracts'
import { date, duration, logError, logFailed, num } from '../lib/format'

const pageSize = 25
const page = ref(1)
const from = ref<number | null>(null)
const to = ref<number | null>(null)
const account = ref('')
const model = ref('')
const status = ref('')
const params = computed(() => {
  const query = new URLSearchParams({ limit: String(pageSize), offset: String((page.value - 1) * pageSize) })
  if (from.value != null) query.set('from', new Date(from.value).toISOString())
  if (to.value != null) query.set('to', new Date(to.value).toISOString())
  if (account.value) query.set('account_id', account.value)
  if (model.value.trim()) query.set('model', model.value.trim())
  if (status.value) query.set('status', status.value)
  return query.toString()
})
const { data, error, loading, reload } = useResource((signal) => api<{ items: RequestLog[] | null; total: number }>(`${admin}/logs?${params.value}`, { signal }))
const accounts = useResource((signal) => api<Items<Account>>(`${admin}/accounts`, { signal }))
const logs = computed(() => data.value?.items ?? [])
const total = computed(() => data.value?.total ?? 0)
const accountOptions = computed(() => [{ label: '全部账号', value: '' }, ...(accounts.data.value?.items ?? []).map((item) => ({ label: item.nickname || item.uid || item.id, value: item.id }))])
const expanded = ref(new Set<string>())
const statuses = [
  { label: '全部状态', value: '' }, { label: '200 成功', value: '200' },
  { label: '400 请求错误', value: '400' }, { label: '401 未授权', value: '401' },
  { label: '403 禁止访问', value: '403' }, { label: '404 未找到', value: '404' },
  { label: '429 请求过多', value: '429' }, { label: '500 服务错误', value: '500' },
  { label: '502 上游错误', value: '502' }, { label: '503 服务不可用', value: '503' },
]
function clear() { from.value = null; to.value = null; account.value = ''; model.value = ''; status.value = ''; page.value = 1 }
function toggle(id: string) { if (expanded.value.has(id)) expanded.value.delete(id); else expanded.value.add(id) }
function code(log: RequestLog) { const value = Number(log.status); return Number.isFinite(value) ? String(value) : String(log.status || '—') }
function tone(log: RequestLog) { return logFailed(log) ? 'bad' : 'good' }
function updateRange(value: [number, number] | null) {
  from.value = value?.[0] ?? null
  to.value = value?.[1] ?? null
}
watch([from, to, account, model, status], () => {
  if (page.value !== 1) page.value = 1
  else void reload()
})
watch(page, reload)
onMounted(() => { void reload(); void accounts.reload() })
</script>

<template>
  <PageHead title="请求日志" description="按时间、账号、模型和 HTTP 状态筛选真实请求记录。"><NButton :loading="loading" @click="reload"><template #icon><Icon name="refresh" :size="16" /></template>刷新日志</NButton></PageHead>
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <section v-if="data" class="panel">
    <div class="log-filters"><label class="field">时间范围<NDatePicker :value="from != null && to != null ? [from, to] : null" type="datetimerange" clearable @update:value="updateRange" /></label><label class="field">账号<NSelect v-model:value="account" :options="accountOptions" clearable /></label><label class="field">模型<NInput v-model:value="model" clearable placeholder="模型标识" /></label><label class="field">结果<NSelect v-model:value="status" :options="statuses" clearable /></label><NButton class="filter-clear" @click="clear">清除筛选</NButton></div>
    <div v-if="logs.length" class="table-scroll"><table class="data-table log-table"><thead><tr><th>开始时间</th><th>模型 / 账号</th><th>结果标签</th><th>状态</th><th>耗时 / TTFT</th><th>Token（输入 / 输出）</th><th>协议</th><th></th></tr></thead><tbody>
      <template v-for="log in logs" :key="log.request_id"><tr :class="{ 'error-row': logFailed(log) }"><td>{{ date(log.started_at) }}<small class="table-sub">ID {{ log.request_id }}</small></td><td><strong>{{ log.model || '—' }}</strong><small class="table-sub">{{ log.account_id || '—' }}</small></td><td>{{ log.result || '—' }}</td><td><span class="badge" :class="tone(log)">{{ code(log) }}</span></td><td>{{ duration(log.duration_ms) }}<small class="table-sub">TTFT {{ duration(log.ttft_ms) }}</small></td><td>{{ num(log.input_tokens) }} / {{ num(log.output_tokens) }}<small class="table-sub">总计 {{ num(log.total_tokens) }} · 缓存 {{ num(log.cached_tokens) }}</small></td><td>{{ log.protocol || '—' }}</td><td><NButton size="small" text aria-label="展开请求错误详情" @click="toggle(log.request_id)"><Icon :name="expanded.has(log.request_id) ? 'close' : 'chevron'" :size="16" /></NButton></td></tr><tr v-if="expanded.has(log.request_id)" class="details-row"><td colspan="8"><div class="log-detail"><b>请求详情</b><span>ID：{{ log.request_id || '—' }}</span><span v-if="logError(log)">错误：{{ logError(log) }}</span><span v-else>未记录额外错误详情。</span></div></td></tr></template>
    </tbody></table></div>
    <EmptyState v-else title="暂无请求日志" description="当前条件没有匹配的记录，或者网关尚未记录请求。" icon="logs" />
    <footer class="pagination-foot"><span>共 {{ num(total) }} 条</span><NPagination v-if="total > pageSize" v-model:page="page" :page-count="Math.ceil(total / pageSize)" :page-size="pageSize" /></footer>
  </section>
</template>
