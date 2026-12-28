<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { NAlert, NButton, NCheckbox, NInput, NModal, NSelect, NSwitch } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import ModalPanel from '../components/ModalPanel.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { APIKey, Items } from '../lib/contracts'
import { date, num, region } from '../lib/format'

interface Usage { requests: number; total_tokens?: number }
const { data, error, loading, reload } = useResource((signal) => api<Items<APIKey>>(`${admin}/keys`, { signal }))
const rows = computed(() => data.value?.items ?? [])
const regionOptions = [{ label: '中国区（cn）', value: 'cn' }, { label: '国际区（intl）', value: 'intl' }]
const note = ref('')
const allowedRegions = ref<string[]>([])
const allowedGroupsText = ref('')
const editing = ref<APIKey>()
const editNote = ref('')
const editRegions = ref<string[]>([])
const editGroupsText = ref('')
const dialogError = ref('')
const creating = ref(false)
const busy = ref('')
const problem = ref('')
const notice = ref('')
const oneTime = ref('')
const acknowledged = ref(false)
const deleteId = ref('')
const usages = ref(new Map<string, Usage>())

function parseList(raw: string): string[] {
  return raw.split(/[，,]/).map((item) => item.trim()).filter(Boolean)
}
function scopeText(row: APIKey): string {
  const parts: string[] = []
  if (row.allowed_regions?.length) parts.push(`区域：${row.allowed_regions.map(region).join(' / ')}`)
  if (row.allowed_groups?.length) parts.push(`分组：${row.allowed_groups.join(', ')}`)
  return parts.length ? parts.join(' · ') : '全部账号'
}
async function create() {
  if (creating.value || busy.value) return
  busy.value = 'create'; problem.value = ''
  try {
    const result = await api<{ key: string; item: APIKey }>(`${admin}/keys`, {
      method: 'POST',
      body: { note: note.value.trim(), allowed_regions: allowedRegions.value, allowed_groups: parseList(allowedGroupsText.value) },
    })
    note.value = ''; allowedRegions.value = []; allowedGroupsText.value = ''
    oneTime.value = result.key; acknowledged.value = false; creating.value = true
    await reload()
  } catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
function openEdit(row: APIKey) {
  editing.value = row
  editNote.value = row.note ?? ''
  editRegions.value = [...(row.allowed_regions ?? [])]
  editGroupsText.value = (row.allowed_groups ?? []).join(', ')
  dialogError.value = ''
}
function closeEdit() { editing.value = undefined; dialogError.value = '' }
async function saveEdit() {
  const row = editing.value
  if (!row || busy.value) return
  busy.value = row.id; dialogError.value = ''; problem.value = ''; notice.value = ''
  try {
    await api(`${admin}/keys/${encodeURIComponent(row.id)}`, {
      method: 'PATCH',
      body: { note: editNote.value.trim(), allowed_regions: editRegions.value, allowed_groups: parseList(editGroupsText.value) },
    })
    closeEdit(); await reload(); notice.value = '密钥设置已保存。'
  } catch (failure) { dialogError.value = messageOf(failure) }
  finally { busy.value = '' }
}
function dismissSecret() { oneTime.value = ''; creating.value = false; acknowledged.value = false }
async function usage(row: APIKey) {
  if (busy.value) return
  if (usages.value.has(row.id)) { usages.value.delete(row.id); return }
  busy.value = row.id; problem.value = ''; notice.value = ''
  try { usages.value.set(row.id, await api<Usage>(`${admin}/keys/${encodeURIComponent(row.id)}/usage`)) }
  catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
async function toggle(row: APIKey, value: boolean) {
  busy.value = row.id; problem.value = ''; notice.value = ''
  try { await api(`${admin}/keys/${encodeURIComponent(row.id)}`, { method: 'PATCH', body: { enabled: value } }); await reload(); notice.value = value ? '密钥已启用。' : '密钥已停用。' }
  catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
async function remove() {
  if (!deleteId.value || busy.value) return
  const id = deleteId.value; busy.value = id; problem.value = ''
  try { await api(`${admin}/keys/${encodeURIComponent(id)}`, { method: 'DELETE' }); deleteId.value = ''; usages.value.delete(id); await reload(); notice.value = '密钥已删除。' }
  catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
async function copySecret() {
  try { await navigator.clipboard.writeText(oneTime.value); notice.value = '已复制密钥，请及时保管。' }
  catch { notice.value = '浏览器无法访问剪贴板，请手动复制。' }
}
onMounted(reload)
</script>

<template>
  <PageHead title="API 密钥" description="管理调用模型网关的访问凭据与账号池隔离范围。完整密钥仅在创建时显示一次。" />
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <NAlert v-if="problem" class="space-bottom" type="error" closable @close="problem = ''">{{ problem }}</NAlert>
  <NAlert v-if="notice" class="space-bottom" type="success" closable @close="notice = ''">{{ notice }}</NAlert>
  <section v-if="data" class="panel keys-panel">
    <header class="table-toolbar"><div class="toolbar-heading"><h2 class="toolbar-title">模型 API 密钥</h2><p class="muted">可为不同密钥限定允许调度的区域与账号分组。</p></div><NButton :loading="loading" @click="reload"><template #icon><Icon name="refresh" :size="16" /></template>刷新</NButton></header>
    <div v-if="rows.length" class="table-scroll"><table class="data-table"><thead><tr><th>备注 / 前缀</th><th>可用范围</th><th>创建时间</th><th>请求用量</th><th>状态</th><th>管理</th></tr></thead><tbody><template v-for="row in rows" :key="row.id"><tr><td><strong>{{ row.note || '未添加备注' }}</strong><small class="table-sub secret-prefix">{{ row.prefix }}</small></td><td>{{ scopeText(row) }}</td><td>{{ date(row.created_at) }}</td><td><template v-if="usages.has(row.id)">{{ num(usages.get(row.id)?.requests) }} 次<small class="table-sub">Token {{ num(usages.get(row.id)?.total_tokens) }}</small></template><span v-else>—</span></td><td><span class="badge" :class="row.enabled ? 'good' : 'neutral'">{{ row.enabled ? '已启用' : '已停用' }}</span></td><td><div class="row-actions"><NSwitch :value="row.enabled" :disabled="busy === row.id" :aria-label="`切换密钥 ${row.prefix}`" @update:value="toggle(row, $event)" /><NButton size="small" text type="primary" :disabled="!!busy" @click="openEdit(row)">编辑</NButton><NButton size="small" text :disabled="!!busy" :loading="busy === row.id" @click="usage(row)">用量</NButton><NButton size="small" text type="error" :disabled="!!busy" @click="deleteId = row.id">删除</NButton></div></td></tr><tr v-if="usages.has(row.id)" class="details-row"><td colspan="6"><div class="usage-detail"><span>请求 {{ num(usages.get(row.id)?.requests) }}</span><span>Token {{ num(usages.get(row.id)?.total_tokens) }}</span></div></td></tr></template></tbody></table></div>
    <EmptyState v-else title="还没有 API 密钥" description="创建一把独立的 API 密钥，供受信任的模型客户端调用网关。" icon="key" />
    <footer class="table-foot">共 {{ rows.length }} 把密钥</footer>
    <form class="create-key" @submit.prevent="create">
      <label class="field">备注<NInput v-model:value="note" :disabled="!!busy" placeholder="例如：国内免费池（可选）" /></label>
      <label class="field">限定区域<NSelect v-model:value="allowedRegions" multiple clearable :options="regionOptions" :disabled="!!busy" placeholder="不限区域" /></label>
      <label class="field">限定分组 / 标签<NInput v-model:value="allowedGroupsText" :disabled="!!busy" placeholder="留空不限，多个用逗号分隔" /></label>
      <NButton type="primary" attr-type="submit" :loading="busy === 'create'">创建 API 密钥</NButton>
    </form>
  </section>
  <ModalPanel v-if="editing" title="编辑 API 密钥" :busy="!!busy" @close="closeEdit">
    <form class="form-stack" @submit.prevent="saveEdit">
      <NAlert v-if="dialogError" type="error">{{ dialogError }}</NAlert>
      <label class="field">备注<NInput v-model:value="editNote" :disabled="!!busy" placeholder="添加密钥备注" /></label>
      <label class="field">限定区域<NSelect v-model:value="editRegions" multiple clearable :options="regionOptions" :disabled="!!busy" placeholder="不限区域" /></label>
      <label class="field">限定分组 / 标签<NInput v-model:value="editGroupsText" :disabled="!!busy" placeholder="留空不限，多个用逗号分隔" /></label>
      <div class="modal-actions"><NButton :disabled="!!busy" @click="closeEdit">取消</NButton><NButton type="primary" attr-type="submit" :loading="busy === editing.id">保存</NButton></div>
    </form>
  </ModalPanel>
  <NModal :show="creating" preset="card" title="API 密钥（仅显示一次）" :closable="!oneTime" :mask-closable="false" :close-on-esc="false" class="secret-modal" @update:show="(show) => { if (!show && acknowledged) dismissSecret() }"><div class="form-stack"><NAlert type="warning" title="离开此窗口后无法再次查看完整密钥">请立即安全保存。密钥仅存在于当前页面内存，不会写入本地存储。</NAlert><div class="secret-value">{{ oneTime }}</div><NButton secondary @click="copySecret"><template #icon><Icon name="copy" :size="16" /></template>复制密钥</NButton><NAlert v-if="notice" type="info">{{ notice }}</NAlert><NCheckbox v-model:checked="acknowledged">我已安全保存或不再需要此密钥。</NCheckbox><div class="modal-actions"><NButton type="primary" :disabled="!acknowledged" @click="dismissSecret">关闭</NButton></div></div></NModal>
  <NModal :show="!!deleteId" preset="card" title="删除 API 密钥" :mask-closable="false" class="delete-modal" @update:show="(show) => { if (!show) deleteId = '' }"><div class="form-stack"><NAlert type="warning">删除后，使用此密钥的模型客户端将无法继续通过网关认证。</NAlert><NAlert v-if="problem" type="error">{{ problem }}</NAlert><div class="modal-actions"><NButton :disabled="!!busy" @click="deleteId = ''">取消</NButton><NButton type="error" :loading="busy === deleteId" @click="remove">确认删除</NButton></div></div></NModal>
</template>
