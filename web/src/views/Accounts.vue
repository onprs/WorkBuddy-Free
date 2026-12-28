<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { NAlert, NButton, NCheckbox, NInput, NSelect, NSwitch } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import ExportAccounts from '../components/ExportAccounts.vue'
import Icon from '../components/Icon.vue'
import ImportAccounts from '../components/ImportAccounts.vue'
import ModalPanel from '../components/ModalPanel.vue'
import OAuthAccount from '../components/OAuthAccount.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { Account, BatchResult, Items, Proxy } from '../lib/contracts'
import { amount, date, num, region } from '../lib/format'

const endpoint = `${admin}/accounts`
const accountList = useResource((signal) => api<Items<Account>>(endpoint, { signal }))
const proxyList = useResource((signal) => api<Items<Proxy>>(`${admin}/proxies`, { signal }))
const { data, error, loading, reload } = accountList
const rows = computed(() => data.value?.items ?? [])
const search = ref('')
const filter = ref('')
const selection = ref(new Set<string>())
const dialog = ref<'import' | 'oauth' | 'edit' | 'delete' | 'export'>()
const reauthTarget = ref<Account>()
const editing = ref<Account>()
const note = ref('')
const group = ref('')
const tagsText = ref('')
const enabled = ref(false)
const proxy = ref('')
const busy = ref(false)
const actionError = ref('')
const actionNotice = ref('')
const dialogError = ref('')
const batchResult = ref<BatchResult>()
const statusNames: Record<string, string> = { available: '可用', ready: '可用', active: '正常', healthy: '正常', enabled: '已启用', disabled: '已停用', expired: '已过期', refreshing: '刷新中', error: '异常', unknown: '未知', ratelimited: '限流中', rate_limited: '限流中', cooldown: '冷却中', exhausted: '额度耗尽', quota_exhausted: '额度耗尽', invalid: '需重新授权', needs_reauth: '需重新授权', reauth_required: '需重新授权' }
const errorNames: Record<string, string> = {
  upstream_unauthorized: '账号凭据已失效，请重新授权登录。',
  upstream_account_restricted: '账号受上游限制，请检查账号状态。',
  upstream_quota_exhausted: '账号可用额度已耗尽，等待补充或签到恢复。',
  upstream_rate_limited: '上游触发限流，账号正在短暂冷却中。',
  upstream_unavailable: '上游服务暂时不可用，稍后自动恢复。',
  upstream_channel_verification: '上游渠道校验未通过，正在短暂冷却中。',
  upstream_transport_error: '上游网络或代理连接异常，正在短暂冷却中。',
}
function formatAccountError(code?: string) {
  if (!code) return ''
  return errorNames[code] || code
}
function statusText(row: Account) {
  if (!row.enabled) return '已停用'
  const key = (row.status || '').toLowerCase()
  return statusNames[key] || row.status || '未知'
}
function statusTone(row: Account) {
  if (!row.enabled) return 'neutral'
  const key = (row.status || '').toLowerCase()
  if (['available', 'ready', 'active', 'healthy', 'enabled'].includes(key)) return 'good'
  if (['expired', 'error', 'exhausted', 'quota_exhausted', 'invalid', 'needs_reauth', 'reauth_required'].includes(key)) return 'bad'
  return 'neutral'
}
function needsReauth(row: Account) {
  const key = (row.status || '').toLowerCase()
  return ['invalid', 'expired', 'needs_reauth', 'reauth_required'].includes(key)
}
const checkinLabels: Record<string, string> = { checked: '已签', already: '已签', pending: '待签', running: '签到中', inactive: '未开启', missed: '未签', failed: '失败', unsupported: '—', disabled: '已停用' }
function checkinText(row: Account) {
  if (row.enterprise || row.checkin_status === 'unsupported') return '—'
  return checkinLabels[row.checkin_status || ''] || '待签'
}
function checkinTone(row: Account) {
  if (row.checkin_status === 'checked' || row.checkin_status === 'already') return 'good'
  if (row.checkin_status === 'failed') return 'bad'
  return 'neutral'
}
function clockTime(value?: string) {
  if (!value) return ''
  const parsed = new Date(value)
  if (Number.isNaN(parsed.getTime())) return ''
  return `${String(parsed.getHours()).padStart(2, '0')}:${String(parsed.getMinutes()).padStart(2, '0')}`
}
function checkinSub(row: Account) {
  if (row.enterprise || row.checkin_status === 'unsupported') return '企业号不适用'
  const parts: string[] = []
  if (row.checkin_credit != null && row.checkin_credit > 0) parts.push(`+${num(row.checkin_credit)} 积分`)
  if (row.checkin_streak && row.checkin_streak > 0) parts.push(`连签 ${num(row.checkin_streak)} 天`)
  if (parts.length) return parts.join(' · ')
  const next = clockTime(row.checkin_next_at)
  if (next && (row.checkin_status === 'pending' || row.checkin_status === 'failed')) return `计划 ${next}`
  return row.checkin_message || '—'
}
const filters = computed(() => [
  { label: '全部状态', value: '' },
  ...Array.from(new Set(rows.value.map(statusText))).map((label) => ({ label, value: label })),
])
const visible = computed(() => {
  const query = search.value.trim().toLowerCase()
  return rows.value.filter((row) => (!filter.value || statusText(row) === filter.value)
    && (!query || [row.id, row.nickname, row.uid, row.note, row.group, ...(row.tags ?? []), region(row.region)].some((value) => value?.toLowerCase().includes(query))))
})
const ids = computed(() => rows.value.filter((row) => selection.value.has(row.id)).map((row) => row.id))
const visibleSelected = computed(() => visible.value.filter((row) => selection.value.has(row.id)).length)
const proxies = computed(() => proxyList.data.value?.items ?? [])
const proxyOptions = computed(() => {
  const options = [{ label: '继承全局代理', value: '' }, { label: '强制直连', value: 'direct' }, ...proxies.value.map((row) => ({ label: row.name, value: row.id }))]
  if (proxy.value && !options.some((row) => row.value === proxy.value)) options.push({ label: `当前代理 · ${proxy.value}`, value: proxy.value })
  return options
})
const actions = [{ value: 'enable', label: '启用' }, { value: 'disable', label: '停用' }, { value: 'check', label: '检查状态' }, { value: 'refresh', label: '刷新凭据' }, { value: 'quota', label: '查询额度' }, { value: 'checkin', label: '每日签到' }, { value: 'welfare', label: '福利维护' }] as const
type Action = (typeof actions)[number]['value'] | 'delete'
const resultLabel: Record<string, string> = { success: '成功', ok: '成功', succeeded: '成功', failed: '失败', error: '失败', enabled: '已启用', disabled: '已停用', deleted: '已删除', refreshed: '已刷新' }
const checkinBusyId = ref('')
function choose(id: string, value: boolean) { if (value) selection.value.add(id); else selection.value.delete(id) }
function chooseVisible(value: boolean) { for (const row of visible.value) choose(row.id, value) }
function parseCommaList(raw: string): string[] {
  return raw.split(/[，,]/).map((item) => item.trim()).filter(Boolean)
}
function groupSummary(row: Account) {
  const parts = [row.plan, row.group, ...(row.tags ?? [])].filter(Boolean)
  return parts.length ? parts.join(' · ') : '—'
}
function startOAuth(target?: Account) {
  reauthTarget.value = target
  editing.value = undefined
  dialogError.value = ''
  dialog.value = 'oauth'
}
function edit(row: Account) {
  editing.value = row; note.value = row.note ?? ''; group.value = row.group ?? ''; tagsText.value = (row.tags ?? []).join(', '); enabled.value = row.enabled; proxy.value = row.proxy_id ?? ''
  dialogError.value = ''; dialog.value = 'edit'
  if (!proxyList.data.value && !proxyList.loading.value) void proxyList.reload()
}
function close() { dialog.value = undefined; editing.value = undefined; reauthTarget.value = undefined; dialogError.value = '' }
async function save() {
  const row = editing.value
  if (!row || busy.value) return
  busy.value = true; dialogError.value = ''
  try {
    await api(`${endpoint}?${new URLSearchParams({ id: row.id })}`, {
      method: 'PATCH',
      body: { note: note.value, group: group.value.trim(), tags: parseCommaList(tagsText.value), enabled: enabled.value, proxy_id: proxy.value },
    })
    close(); actionNotice.value = '账号设置已保存。'; await reload()
  } catch (failure) { dialogError.value = messageOf(failure) }
  finally { busy.value = false }
}
async function batch(action: Action) {
  if (busy.value || !ids.value.length) return
  busy.value = true; batchResult.value = undefined; actionError.value = ''; actionNotice.value = ''; dialogError.value = ''
  try {
    batchResult.value = await api<BatchResult>(`${endpoint}/batch`, { method: 'POST', body: { ids: ids.value, action } })
    if (action === 'delete') close()
    await reload()
    for (const id of selection.value) if (!rows.value.some((row) => row.id === id)) selection.value.delete(id)
  } catch (failure) {
    if (action === 'delete') dialogError.value = messageOf(failure)
    else actionError.value = messageOf(failure)
  } finally { busy.value = false }
}
async function checkinOne(row: Account, welfare = false) {
  if (busy.value || checkinBusyId.value) return
  checkinBusyId.value = row.id
  actionError.value = ''
  actionNotice.value = ''
  try {
    const resp = await api<{ ok: boolean; result?: { message?: string }; message?: string }>(`${endpoint}/checkin`, { method: 'POST', body: { id: row.id, welfare } })
    if (resp.ok) actionNotice.value = resp.result?.message || '操作已完成。'
    else actionError.value = resp.message || '操作未成功。'
    await reload()
  } catch (failure) {
    actionError.value = messageOf(failure)
  } finally {
    checkinBusyId.value = ''
  }
}
function exported() { close(); actionNotice.value = '已发起 JSON 下载，请妥善保管文件。' }
onMounted(reload)
</script>

<template>
  <PageHead title="账号管理" description="接入上游账号，检查凭据与额度，配置网关调度。">
    <NButton @click="dialog = 'import'"><template #icon><Icon name="upload" :size="16" /></template>导入 JSON</NButton>
    <NButton type="primary" @click="startOAuth()"><template #icon><Icon name="plus" :size="17" /></template>OAuth 接入</NButton>
  </PageHead>
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <NAlert v-if="actionError" class="space-bottom" type="error" closable @close="actionError = ''">{{ actionError }}</NAlert>
  <NAlert v-if="actionNotice" class="space-bottom" type="success" closable @close="actionNotice = ''">{{ actionNotice }}</NAlert>
  <NAlert v-if="batchResult" class="space-bottom" :type="batchResult.failed ? 'warning' : 'success'" closable @close="batchResult = undefined">
    <b>批量操作：成功 {{ batchResult.succeeded }} 个，失败 {{ batchResult.failed }} 个。</b>
    <details v-if="batchResult.items?.length"><summary>查看逐项结果</summary><ul class="feedback-list"><li v-for="entry in batchResult.items" :key="entry.id">{{ entry.id }} · {{ resultLabel[entry.status] || entry.status }}<span v-if="entry.message"> · {{ entry.message }}</span><span v-else-if="entry.error"> · {{ entry.error }}</span></li></ul></details>
  </NAlert>
  <section v-if="data" class="panel">
    <header class="table-toolbar">
      <div class="toolbar-fields"><NInput v-model:value="search" clearable placeholder="搜索账号、UID、备注或分组" class="search-field" :input-props="{ 'aria-label': '搜索账号' }"><template #prefix><Icon name="search" :size="16" /></template></NInput><NSelect v-model:value="filter" :options="filters" class="filter-field" aria-label="筛选账号状态" /></div>
      <NButton :loading="loading" @click="reload"><template #icon><Icon name="refresh" :size="16" /></template>刷新列表</NButton>
    </header>
    <div v-if="ids.length" class="batch-toolbar">
      <strong>已选 {{ ids.length }} 个</strong>
      <NButton v-for="action in actions" :key="action.value" size="small" secondary :disabled="busy" @click="batch(action.value)">{{ action.label }}</NButton>
      <NButton size="small" secondary :disabled="busy" @click="dialog = 'export'"><template #icon><Icon name="download" :size="14" /></template>导出 JSON</NButton>
      <NButton size="small" type="error" secondary :disabled="busy" @click="dialog = 'delete'">删除</NButton>
      <NButton size="small" quaternary :disabled="busy" @click="selection.clear()">取消选择</NButton>
    </div>
    <div v-if="visible.length" class="table-scroll">
      <table class="data-table accounts-table">
        <thead><tr><th class="col-check"><NCheckbox :checked="visibleSelected === visible.length" :indeterminate="visibleSelected > 0 && visibleSelected < visible.length" :aria-label="'选择当前列表所有账号'" @update:checked="chooseVisible" /></th><th>账号</th><th>区域 / 套餐</th><th>状态</th><th>今日签到</th><th>额度</th><th>请求 / 并发</th><th>最后使用</th><th class="col-actions">操作</th></tr></thead>
        <tbody><tr v-for="row in visible" :key="row.id">
          <td class="col-check"><NCheckbox :checked="selection.has(row.id)" :aria-label="`选择账号 ${row.nickname || row.id}`" @update:checked="(value) => choose(row.id, value)" /></td>
          <td><strong>{{ row.nickname || row.uid || row.id }}</strong><small class="table-sub text-mono">{{ row.note || row.id }}</small></td>
          <td>{{ region(row.region) }}<small class="table-sub">{{ groupSummary(row) }}</small></td>
          <td><span class="badge" :class="statusTone(row)">{{ statusText(row) }}</span></td>
          <td :title="row.checkin_message || ''"><span class="badge" :class="checkinTone(row)">{{ checkinText(row) }}</span><small class="table-sub">{{ checkinSub(row) }}</small></td>
          <td>{{ amount(row.quota_remaining, row.quota_unit) }}<small v-if="row.quota_total != null" class="table-sub">总额度 {{ amount(row.quota_total, row.quota_unit) }}</small></td>
          <td>{{ num(row.requests) }} / {{ num(row.concurrency) }}<small v-if="row.tokens != null" class="table-sub">Token {{ num(row.tokens) }}</small></td>
          <td>{{ date(row.last_used_at) }}</td>
          <td class="col-actions"><div class="row-actions"><NButton v-if="needsReauth(row)" size="small" text type="warning" :disabled="busy" @click="startOAuth(row)">重新授权</NButton><NButton v-if="!row.enterprise" size="small" text type="primary" :loading="checkinBusyId === row.id" :disabled="busy || !!checkinBusyId" @click="checkinOne(row)">签到</NButton><NButton size="small" text type="primary" @click="edit(row)">详情 / 编辑</NButton></div></td>
        </tr></tbody>
      </table>
    </div>
    <EmptyState v-else-if="!rows.length" title="还没有接入账号" description="使用官方 OAuth 授权，或导入已有的 JSON 凭据，即可开始使用网关。" icon="users" />
    <EmptyState v-else title="没有符合条件的账号" description="试试清除搜索词或状态筛选。" icon="search" />
    <footer class="table-foot">显示 {{ visible.length }} 个账号 · 共 {{ rows.length }} 个</footer>
  </section>
  <ImportAccounts v-if="dialog === 'import'" @close="close" @changed="reload" />
  <OAuthAccount v-if="dialog === 'oauth'" :target-account="reauthTarget" @close="close" @changed="reload" />
  <ExportAccounts v-if="dialog === 'export'" :ids="ids" @close="close" @exported="exported" />
  <ModalPanel v-if="dialog === 'delete'" title="删除选中的账号" :busy="busy" @close="close">
    <div class="form-stack"><NAlert type="warning">将永久删除 {{ ids.length }} 个账号的本地凭据，网关将无法再调度这些账号。</NAlert><NAlert v-if="dialogError" type="error">{{ dialogError }}</NAlert><div class="modal-actions"><NButton :disabled="busy" @click="close">取消</NButton><NButton type="error" :loading="busy" @click="batch('delete')">确认删除</NButton></div></div>
  </ModalPanel>
  <ModalPanel v-if="dialog === 'edit' && editing" title="账号详情 / 编辑" :busy="busy" wide @close="close">
    <form class="form-stack" @submit.prevent="save">
      <dl class="detail-grid"><div><dt>账号 ID</dt><dd class="break-text">{{ editing.id }}</dd></div><div><dt>UID</dt><dd>{{ editing.uid || '—' }}</dd></div><div><dt>访问令牌</dt><dd>{{ editing.access_token ? '••••••••' : '—' }}</dd></div><div><dt>凭据过期</dt><dd>{{ date(editing.expires_at) }}</dd></div><div><dt>上次刷新</dt><dd>{{ date(editing.last_refresh_at) }}</dd></div><div><dt>额度重置</dt><dd>{{ date(editing.quota_reset_at) }}</dd></div><div><dt>今日签到</dt><dd>{{ checkinText(editing) }} · {{ editing.checkin_message || '—' }}</dd></div><div><dt>上次签到</dt><dd>{{ date(editing.checkin_last_at) }}</dd></div></dl>
      <NAlert v-if="editing.last_error" type="warning" title="账号最近错误">{{ formatAccountError(editing.last_error) }}</NAlert>
      <NAlert v-if="dialogError" type="error">{{ dialogError }}</NAlert>
      <label class="field">账号备注<NInput v-model:value="note" placeholder="添加账号备注" :disabled="busy" /></label>
      <label class="field">账号分组<NInput v-model:value="group" placeholder="例如：free、pro、enterprise（可选）" :disabled="busy" /></label>
      <label class="field">账号标签<NInput v-model:value="tagsText" placeholder="多个标签用逗号分隔（可选）" :disabled="busy" /></label>
      <label class="field">出站代理<NSelect v-model:value="proxy" :options="proxyOptions" :loading="proxyList.loading.value" :disabled="busy || proxyList.loading.value" /></label>
      <NAlert v-if="proxyList.error.value" type="warning" title="无法读取出站代理列表">{{ proxyList.error.value }}</NAlert>
      <div class="switch-field"><label for="account-enabled">参与网关调度</label><NSwitch id="account-enabled" v-model:value="enabled" :disabled="busy" /></div>
      <div class="modal-actions"><NButton :disabled="busy" @click="startOAuth(editing)">重新授权</NButton><NButton :disabled="busy" @click="close">取消</NButton><NButton type="primary" attr-type="submit" :loading="busy">保存账号</NButton></div>
    </form>
  </ModalPanel>
</template>
