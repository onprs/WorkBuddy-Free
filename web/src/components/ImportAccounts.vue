<script setup lang="ts">
import { computed, onScopeDispose, ref } from 'vue'
import { NAlert, NButton, NInput, NSelect } from 'naive-ui'
import Icon from './Icon.vue'
import ModalPanel from './ModalPanel.vue'
import { admin, api, messageOf } from '../lib/api'
import type { ImportResult } from '../lib/contracts'

const emit = defineEmits<{ close: []; changed: [] }>()
const limit = 16 * 1024 * 1024
const encoder = new TextEncoder()
const files = ref<File[]>([])
const text = ref('')
const region = ref('')
const error = ref('')
const result = ref<ImportResult>()
const problems = ref<string[]>([])
const busy = ref(false)
const dragging = ref(false)
const previewed = ref(false)
const committed = ref(false)
let prepared: { region?: string; credential: unknown } | undefined
const valid = computed(() => (result.value?.items ?? []).some((item) => item.status === 'new' || item.status === 'update'))
const options = [{ label: '从凭据识别', value: '' }, { label: '中国区', value: 'cn' }, { label: '国际区', value: 'intl' }]
const statusLabel = { new: '新账号', update: '更新已有账号', imported: '已导入', failed: '失败' }
function invalidate() { prepared = undefined; previewed.value = false; result.value = undefined; problems.value = []; error.value = '' }
function addFiles(incoming: FileList | null) {
  dragging.value = false
  if (!incoming?.length || busy.value || committed.value) return
  const all = [...files.value, ...incoming]
  if (all.some((file) => !/\.json$/i.test(file.name))) { error.value = '请选择 .json 格式的凭据文件。'; return }
  if (all.reduce((total, file) => total + file.size, 0) + encoder.encode(text.value).byteLength > limit) { error.value = '文件与文本合计不可超过 16 MiB。'; return }
  invalidate()
  files.value = all
}
function pick(event: Event) { const input = event.target as HTMLInputElement; addFiles(input.files); input.value = '' }
function drop(event: DragEvent) { addFiles(event.dataTransfer?.files ?? null) }
function remove(index: number) { files.value.splice(index, 1); invalidate() }
function parse(raw: string): object {
  const value: unknown = JSON.parse(raw.replace(/^\uFEFF/, ''))
  if (!value || typeof value !== 'object') throw new Error('不是 JSON 对象或数组')
  return value
}
function flatten(value: object): unknown[] {
  if (Array.isArray(value)) return value
  if ('accounts' in value) {
    if (!Array.isArray(value.accounts)) throw new Error('accounts 必须为数组')
    return value.accounts
  }
  return [value]
}
async function preview() {
  if (busy.value) return
  invalidate()
  busy.value = true
  try {
    if (files.value.reduce((sum, file) => sum + file.size, 0) + encoder.encode(text.value).byteLength > limit) throw new Error('文件与文本合计不可超过 16 MiB。')
    const sources: object[] = []
    async function add(name: string, read: () => Promise<string>) {
      try { const value = parse(await read()); if (!flatten(value).length) throw new Error('不含任何凭据'); sources.push(value) }
      catch { problems.value.push(`${name}：无法读取有效的 JSON 凭据，已跳过。`) }
    }
    for (const file of files.value) await add(file.name, () => file.text())
    if (text.value.trim()) await add('粘贴文本', async () => text.value)
    if (!sources.length) throw new Error('请提供至少一份有效的凭据文档。')
    const credential = sources.length === 1 ? sources[0] : sources.flatMap(flatten)
    prepared = { region: region.value || undefined, credential }
    if (encoder.encode(JSON.stringify(prepared)).byteLength > limit) throw new Error('导入请求不可超过 16 MiB，请分批导入。')
    result.value = await api<ImportResult>(`${admin}/accounts/import?preview=1`, { method: 'POST', body: prepared })
    previewed.value = true
  } catch (failure) { prepared = undefined; error.value = messageOf(failure) }
  finally { busy.value = false }
}
async function commit() {
  if (busy.value || !prepared || !valid.value) return
  busy.value = true; error.value = ''
  try {
    result.value = await api<ImportResult>(`${admin}/accounts/import`, { method: 'POST', body: prepared })
    committed.value = true; prepared = undefined; text.value = ''; files.value = []
    emit('changed')
  } catch (failure) { error.value = messageOf(failure) }
  finally { busy.value = false }
}
onScopeDispose(() => { prepared = undefined; text.value = ''; files.value = [] })
</script>

<template>
  <ModalPanel title="导入账号凭据" :busy="busy" wide @close="$emit('close')">
    <div class="form-stack">
      <p class="muted">支持单个凭据、JSON 数组及含 <code>accounts</code> 的凭据包。先预览，再确认导入。</p>
      <template v-if="!committed">
        <label class="field">默认区域<NSelect :value="region" :options="options" :disabled="busy" @update:value="(value) => { region = value; invalidate() }" /></label>
        <label class="drop-zone" :class="{ dragging }" @dragover.prevent="dragging = !busy" @dragleave.prevent="dragging = false" @drop.prevent="drop">
          <Icon name="upload" :size="22" /><b>拖放 JSON 文件或点击选择</b><span>可选多个文件 · 文件与文本总计 ≤ 16 MiB</span><input type="file" multiple accept=".json,application/json" :disabled="busy" @change="pick" />
        </label>
        <ul v-if="files.length" class="file-list"><li v-for="(file, i) in files" :key="i"><span>{{ file.name }}</span><NButton size="tiny" quaternary :disabled="busy" @click="remove(i)">移除</NButton></li></ul>
        <label class="field">或粘贴 JSON<NInput :value="text" type="textarea" :autosize="{ minRows: 3, maxRows: 6 }" :disabled="busy" placeholder="粘贴账号凭据 JSON" :input-props="{ autocomplete: 'off', spellcheck: false }" @update:value="(value) => { text = value; invalidate() }" /></label>
      </template>
      <NAlert v-if="error" type="error">{{ error }}</NAlert>
      <NAlert v-if="problems.length" type="warning" title="跳过的文件或文本"><ul class="feedback-list"><li v-for="(problem, i) in problems" :key="i">{{ problem }}</li></ul></NAlert>
      <div v-if="result" class="result-list">
        <b>{{ committed ? `导入成功 ${result.succeeded} 条` : `可导入 ${result.succeeded ?? (result.items ?? []).filter((item) => item.status !== 'failed').length} 条` }} · 失败 {{ result.failed ?? (result.items ?? []).filter((item) => item.status === 'failed').length }} 条</b>
        <ul class="feedback-list"><li v-for="item in result.items ?? []" :key="item.index"><span class="badge" :class="item.status === 'failed' ? 'bad' : 'good'">{{ statusLabel[item.status] }}</span> 第 {{ item.index }} 条<span v-if="item.account"> · {{ item.account.nickname || item.account.uid || item.account.id }}</span><span v-if="item.error"> · {{ item.error }}</span></li></ul>
      </div>
      <div class="modal-actions"><NButton :disabled="busy" @click="$emit('close')">{{ committed ? '完成' : '取消' }}</NButton><NButton v-if="!committed" type="primary" :loading="busy" :disabled="previewed && !valid" @click="previewed ? commit() : preview()">{{ previewed ? '确认导入' : '预览导入' }}</NButton></div>
    </div>
  </ModalPanel>
</template>
