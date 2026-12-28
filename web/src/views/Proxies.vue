<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { NAlert, NButton, NInput } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import ModalPanel from '../components/ModalPanel.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { Items, Proxy } from '../lib/contracts'
import { duration, maskProxy, num } from '../lib/format'

const { data, error, loading, reload } = useResource((signal) => api<Items<Proxy>>(`${admin}/proxies`, { signal }))
const rows = computed(() => data.value?.items ?? [])
const dialog = ref<'add' | 'edit' | 'delete'>()
const editing = ref<Proxy>()
const name = ref('')
const url = ref('')
const fieldError = ref('')
const actionError = ref('')
const notice = ref('')
const busy = ref(false)
const tests = ref(new Map<string, { status: number | string; latency_ms: number }>())
function open(mode: 'add' | 'edit', row?: Proxy) {
  dialog.value = mode; editing.value = row
  name.value = row?.name ?? ''; url.value = row?.url ?? ''; fieldError.value = ''
}
function close() { dialog.value = undefined; editing.value = undefined; fieldError.value = '' }
async function save() {
  if (busy.value || !name.value.trim() || !url.value.trim()) { fieldError.value = '名称和代理 URL 均为必填。'; return }
  let parsed: URL
  try { parsed = new URL(url.value.trim()); if (!['http:', 'https:', 'socks5:', 'socks5h:'].includes(parsed.protocol)) throw new Error() }
  catch { fieldError.value = '请输入有效的 HTTP、HTTPS、SOCKS5 或 SOCKS5H 代理 URL。'; return }
  if ((parsed.protocol === 'socks5:' || parsed.protocol === 'socks5h:') && window.location.protocol === 'https:' && !window.isSecureContext) { fieldError.value = '浏览器当前不允许安全页面访问。'; return }
  busy.value = true; fieldError.value = ''; actionError.value = ''
  try {
    if (dialog.value === 'add') await api(`${admin}/proxies`, { method: 'POST', body: { name: name.value.trim(), url: url.value.trim() } })
    else if (editing.value) await api(`${admin}/proxies/${encodeURIComponent(editing.value.id)}`, { method: 'PATCH', body: { name: name.value.trim(), url: url.value.trim() } })
    close(); await reload(); notice.value = '代理设置已保存。'
  } catch (failure) { fieldError.value = messageOf(failure) }
  finally { busy.value = false }
}
async function test(row: Proxy) {
  busy.value = true; actionError.value = ''; notice.value = ''
  try {
    const result = await api<{ status: number | string; latency_ms: number }>(`${admin}/proxies/${encodeURIComponent(row.id)}/test`, { method: 'POST', body: {} })
    tests.value.set(row.id, result)
    notice.value = `代理「${row.name}」测试状态 ${result.status}，耗时 ${num(result.latency_ms)} ms。`
  } catch (failure) { actionError.value = messageOf(failure) }
  finally { busy.value = false }
}
async function remove() {
  if (!editing.value || busy.value) return
  busy.value = true; actionError.value = ''; fieldError.value = ''
  try { await api(`${admin}/proxies/${encodeURIComponent(editing.value.id)}`, { method: 'DELETE' }); close(); await reload(); notice.value = '代理已删除。' }
  catch (failure) { fieldError.value = messageOf(failure) }
  finally { busy.value = false }
}
function askRemove(row: Proxy) { editing.value = row; fieldError.value = ''; dialog.value = 'delete' }
onMounted(reload)
</script>

<template>
  <PageHead title="网络代理" description="配置账号的出站代理。代理地址在列表中始终隐藏。"><NButton type="primary" @click="open('add')"><template #icon><Icon name="plus" :size="16" /></template>添加代理</NButton></PageHead>
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <NAlert v-if="actionError" class="space-bottom" type="error" closable @close="actionError = ''">{{ actionError }}</NAlert>
  <NAlert v-if="notice" class="space-bottom" type="success" closable @close="notice = ''">{{ notice }}</NAlert>
  <section v-if="data" class="panel">
    <header class="table-toolbar"><div class="toolbar-heading"><h2 class="toolbar-title">代理节点</h2><p class="muted">使用账号编辑选择指定代理、继承全局代理或强制直连。</p></div><NButton :loading="loading" @click="reload"><template #icon><Icon name="refresh" :size="16" /></template>刷新</NButton></header>
    <div v-if="rows.length" class="table-scroll"><table class="data-table"><thead><tr><th>名称</th><th>代理地址</th><th>连通性测试</th><th>操作</th></tr></thead><tbody><tr v-for="row in rows" :key="row.id"><td><strong>{{ row.name }}</strong></td><td><span class="masked-url" :title="maskProxy(row.url)"><Icon name="shield" :size="15" />{{ maskProxy(row.url) }}</span></td><td><template v-if="tests.has(row.id)"><span class="badge" :class="Number(tests.get(row.id)?.status) < 400 ? 'good' : 'bad'">状态 {{ tests.get(row.id)?.status }}</span><small class="table-sub">{{ duration(tests.get(row.id)?.latency_ms) }}</small></template><span v-else class="muted">尚未测试</span></td><td><div class="row-actions"><NButton size="small" text type="primary" :disabled="busy" @click="test(row)">测试</NButton><NButton size="small" text type="primary" :disabled="busy" @click="open('edit', row)">编辑</NButton><NButton size="small" text type="error" :disabled="busy" @click="askRemove(row)">删除</NButton></div></td></tr></tbody></table></div>
    <EmptyState v-else title="尚未配置代理" description="你可以按需配置出站代理，也可以为单个账号选择强制直连。" icon="globe" />
    <footer class="table-foot">共 {{ rows.length }} 个代理</footer>
  </section>
  <ModalPanel v-if="dialog === 'add' || dialog === 'edit'" :title="dialog === 'add' ? '添加代理' : '编辑代理'" :busy="busy" @close="close"><form class="form-stack" @submit.prevent="save"><p class="muted">输入的代理 URL 仅用于此配置，不会在列表中显示原值。</p><label class="field">名称<NInput v-model:value="name" placeholder="例如：东京出口" :disabled="busy" /></label><label class="field">代理 URL<NInput v-model:value="url" type="password" show-password-on="click" placeholder="http(s)://… 或 socks5(h)://…" :input-props="{ autocomplete: 'off' }" :disabled="busy" /></label><NAlert v-if="fieldError" type="error">{{ fieldError }}</NAlert><div class="modal-actions"><NButton :disabled="busy" @click="close">取消</NButton><NButton type="primary" attr-type="submit" :loading="busy">保存代理</NButton></div></form></ModalPanel>
  <ModalPanel v-if="dialog === 'delete' && editing" title="删除代理" :busy="busy" @close="close"><div class="form-stack"><NAlert type="warning">删除代理「{{ editing.name }}」后，关联账号的后续路由将按服务端设置处理。</NAlert><NAlert v-if="fieldError" type="error">{{ fieldError }}</NAlert><div class="modal-actions"><NButton :disabled="busy" @click="close">取消</NButton><NButton type="error" :loading="busy" @click="remove">确认删除</NButton></div></div></ModalPanel>
</template>
