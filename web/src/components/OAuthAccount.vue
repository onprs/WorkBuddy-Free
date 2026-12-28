<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { NAlert, NButton, NCheckbox, NSelect } from 'naive-ui'
import ModalPanel from './ModalPanel.vue'
import Icon from './Icon.vue'
import { admin, api, messageOf } from '../lib/api'
import type { Account, OAuthAccountInfo, OAuthPoll, OAuthStart } from '../lib/contracts'
import { date, region as formatRegion } from '../lib/format'

const props = defineProps<{ targetAccount?: Account }>()
const emit = defineEmits<{ changed: []; close: [] }>()
const region = ref(props.targetAccount?.region || 'cn')
const forceLogin = ref(true)
const flow = ref<OAuthStart>()
const waiting = ref(false)
const starting = ref(false)
const polling = ref(false)
const confirming = ref(false)
const pending = ref<OAuthPoll>()
const imported = ref<OAuthAccountInfo>()
const importedUpdated = ref(false)
const copied = ref(false)
const error = ref('')

let timer: number | undefined
let copyTimer: number | undefined
let controller: AbortController | undefined
let wakeListening = false

const activeRegion = computed(() => flow.value?.region || region.value)
const busy = computed(() => starting.value || confirming.value)
const isReauth = computed(() => !!props.targetAccount)
const targetLabel = computed(() => props.targetAccount?.nickname || props.targetAccount?.uid || props.targetAccount?.id || '')
const targetMismatch = computed(() => !!(props.targetAccount && pending.value?.account && pending.value.account.id !== props.targetAccount.id))

function onWake() {
  if (document.visibilityState === 'hidden') return
  if (flow.value && waiting.value && !polling.value && !pending.value && !imported.value) {
    void poll()
  }
}

function attachWakeListeners() {
  if (wakeListening) return
  wakeListening = true
  window.addEventListener('focus', onWake)
  document.addEventListener('visibilitychange', onWake)
}

function detachWakeListeners() {
  if (!wakeListening) return
  wakeListening = false
  window.removeEventListener('focus', onWake)
  document.removeEventListener('visibilitychange', onWake)
}

function stopPolling() {
  window.clearTimeout(timer)
  controller?.abort()
  waiting.value = false
  detachWakeListeners()
}

function cancelRemote(id?: string) {
  if (!id) return
  void api(`${admin}/accounts/oauth/${encodeURIComponent(id)}/cancel`, { method: 'POST' }).catch(() => {})
}

async function start() {
  const prevId = flow.value?.id
  stopPolling()
  if (prevId && !imported.value) cancelRemote(prevId)
  flow.value = undefined
  pending.value = undefined
  imported.value = undefined
  importedUpdated.value = false
  copied.value = false
  error.value = ''
  starting.value = true
  const request = new AbortController()
  controller = request
  try {
    const body = region.value === 'cn' ? { region: region.value, force_login: forceLogin.value } : { region: region.value }
    const result = await api<OAuthStart>(`${admin}/accounts/oauth/start`, { method: 'POST', body, signal: request.signal })
    const url = new URL(result.auth_url)
    if (url.protocol !== 'https:' || url.username || url.password) throw new Error('管理服务未返回有效的 HTTPS 授权链接。')
    flow.value = result
  } catch (failure) {
    if (!request.signal.aborted) error.value = messageOf(failure)
  } finally {
    starting.value = false
  }
}

async function poll() {
  const login = flow.value
  if (!login || polling.value || confirming.value || imported.value || pending.value) return
  window.clearTimeout(timer)
  if (login.expires_at && Date.parse(login.expires_at) <= Date.now()) {
    stopPolling()
    flow.value = undefined
    error.value = '授权会话已过期，请重新创建。'
    return
  }
  waiting.value = true
  attachWakeListeners()
  polling.value = true
  error.value = ''
  const request = new AbortController()
  controller = request
  try {
    const result = await api<OAuthPoll>(`${admin}/accounts/oauth/${encodeURIComponent(login.id)}/poll`, { method: 'POST', signal: request.signal })
    if (result.status === 'confirm' && result.account) {
      stopPolling()
      pending.value = result
    } else if (result.status === 'success') {
      stopPolling()
      flow.value = undefined
      imported.value = result.account
      importedUpdated.value = !!result.updated
      emit('changed')
    } else if (result.status === 'pending') {
      timer = window.setTimeout(() => { void poll() }, 2500)
    } else {
      stopPolling()
      flow.value = undefined
      error.value = result.message || '授权失败或会话已过期，请重试。'
    }
  } catch (failure) {
    if (!request.signal.aborted) {
      stopPolling()
      error.value = messageOf(failure)
    }
  } finally {
    polling.value = false
  }
}

async function confirmImport() {
  const login = flow.value
  if (!login || confirming.value) return
  confirming.value = true
  error.value = ''
  try {
    const result = await api<OAuthPoll>(`${admin}/accounts/oauth/${encodeURIComponent(login.id)}/confirm`, { method: 'POST' })
    if (result.status === 'success') {
      flow.value = undefined
      pending.value = undefined
      imported.value = result.account
      importedUpdated.value = !!result.updated
      emit('changed')
    } else {
      error.value = result.message || '确认导入失败，请重试。'
    }
  } catch (failure) {
    error.value = messageOf(failure)
  } finally {
    confirming.value = false
  }
}

async function discardAndRestart() {
  const id = flow.value?.id
  stopPolling()
  flow.value = undefined
  pending.value = undefined
  if (id) cancelRemote(id)
  await start()
}

function resetToStart() {
  const id = flow.value?.id
  stopPolling()
  if (id && !imported.value) cancelRemote(id)
  flow.value = undefined
  pending.value = undefined
  imported.value = undefined
  importedUpdated.value = false
  copied.value = false
  error.value = ''
}

function beginWaiting() {
  if (!waiting.value && flow.value && !pending.value) {
    waiting.value = true
    attachWakeListeners()
    timer = window.setTimeout(() => { void poll() }, 1000)
  }
}

function fallbackCopy(text: string) {
  const area = document.createElement('textarea')
  area.value = text
  area.setAttribute('readonly', '')
  area.style.position = 'fixed'
  area.style.top = '0'
  area.style.opacity = '0'
  document.body.appendChild(area)
  area.select()
  let ok = false
  try { ok = document.execCommand('copy') } catch { ok = false }
  document.body.removeChild(area)
  return ok
}

async function copyLink() {
  const url = flow.value?.auth_url
  if (!url) return
  let ok = false
  if (navigator.clipboard?.writeText) {
    try { await navigator.clipboard.writeText(url); ok = true } catch { ok = fallbackCopy(url) }
  } else {
    ok = fallbackCopy(url)
  }
  if (!ok) {
    error.value = '浏览器未授予剪贴板权限，请手动全选下方链接复制。'
    return
  }
  copied.value = true
  window.clearTimeout(copyTimer)
  copyTimer = window.setTimeout(() => { copied.value = false }, 3500)
  beginWaiting()
}

function handleClose() {
  stopPolling()
  if (flow.value?.id && !imported.value) cancelRemote(flow.value.id)
  emit('close')
}

onMounted(() => {
  if (props.targetAccount) {
    void start()
  }
})

onScopeDispose(() => {
  stopPolling()
  window.clearTimeout(copyTimer)
  if (flow.value?.id && !imported.value) cancelRemote(flow.value.id)
})
</script>

<template>
  <ModalPanel :title="isReauth ? '重新授权账号' : 'OAuth 授权接入'" :busy="busy" @close="handleClose">
    <div class="form-stack">
      <NAlert v-if="isReauth && targetAccount" type="info">
        正在为 {{ formatRegion(targetAccount.region) }} 账号「{{ targetLabel }}」重新授权，请在官方页面使用同一账号完成登录。
      </NAlert>
      <p v-else class="muted">选择账号所属区域后，在官方页面完成登录与授权。请核对最终授权账号后确认导入网关。</p>
      <NAlert v-if="error" type="error" closable @close="error = ''">{{ error }}</NAlert>

      <template v-if="imported">
        <NAlert type="success">{{ importedUpdated ? '授权账号凭据已更新。' : '新账号已成功接入网关。' }}</NAlert>
        <dl class="detail-grid">
          <div><dt>账号区域</dt><dd>{{ formatRegion(imported.region) }}</dd></div>
          <div><dt>账号昵称</dt><dd>{{ imported.nickname || '—' }}</dd></div>
          <div><dt>UID</dt><dd class="break-text">{{ imported.uid || imported.id }}</dd></div>
          <div><dt>登录域名</dt><dd class="break-text">{{ imported.domain || '—' }}</dd></div>
        </dl>
        <div class="modal-actions">
          <NButton @click="resetToStart">继续接入账号</NButton>
          <NButton type="primary" @click="handleClose">完成</NButton>
        </div>
      </template>

      <template v-else-if="pending?.account">
        <dl class="detail-grid">
          <div><dt>账号区域</dt><dd>{{ formatRegion(pending.account.region) }}</dd></div>
          <div><dt>账号昵称</dt><dd>{{ pending.account.nickname || '—' }}</dd></div>
          <div><dt>UID</dt><dd class="break-text">{{ pending.account.uid || pending.account.id }}</dd></div>
          <div><dt>接入方式</dt><dd>{{ pending.exists ? '覆盖更新已有账号' : '新增账号' }}</dd></div>
        </dl>
        <NAlert v-if="targetMismatch" type="error" title="授权账号与待重新授权的原账号不一致">
          当前返回账号为「{{ pending.account.nickname || pending.account.uid || pending.account.id }}」，与目标账号「{{ targetLabel }}」不同。如需刷新原账号，请点击「放弃并换号重试」并改用无痕窗口登录原账号。
        </NAlert>
        <NAlert v-else-if="pending.exists" type="warning" title="网关中已存在该账号">
          若当前是浏览器沿用原登录态触发了快速登录、尚未切换到新账号，请点击「放弃并换号重试」并复制新链接到浏览器无痕窗口打开；如确实需要刷新此账号凭据，请点击「确认覆盖更新」。
        </NAlert>
        <NAlert v-else type="info">
          已获取官方授权结果，请核对上方账号是否为目标账号后再导入。
        </NAlert>
        <div class="modal-actions">
          <NButton :disabled="busy" @click="handleClose">取消</NButton>
          <NButton :disabled="busy" @click="discardAndRestart">放弃并换号重试</NButton>
          <NButton type="primary" :loading="confirming" @click="confirmImport">{{ pending.exists ? '确认覆盖更新' : '确认导入网关' }}</NButton>
        </div>
      </template>

      <template v-else-if="flow">
        <NAlert v-if="waiting" type="info">正在等待官方授权结果，在浏览器的授权标签页或无痕窗口完成登录后返回即可。</NAlert>
        <p v-else class="muted">授权链接已生成<span v-if="flow.expires_at">，有效至 {{ date(flow.expires_at) }}</span>。</p>
        <NAlert v-if="activeRegion === 'intl'" type="warning">
          若当前浏览器已登录过其他国际区账号，直接点击可能会快速自动登录原账号。建议点击下方「复制授权链接」，粘贴到浏览器的无痕/隐私窗口中再登录目标账号。
        </NAlert>
        <NAlert v-else type="info">
          如使用 QQ 登录并需要切换为非本机在线 QQ 的其他账号，建议复制链接到浏览器无痕窗口后选择 QQ 扫码登录。
        </NAlert>
        <a class="oauth-link" :href="flow.auth_url" target="_blank" rel="noopener noreferrer" @click="beginWaiting">在当前浏览器打开授权页面 <Icon name="external" :size="17" /></a>
        <NButton secondary block @click="copyLink">
          <template #icon><Icon name="copy" :size="16" /></template>
          {{ copied ? '已复制链接，请粘贴到无痕/隐私窗口打开' : '复制授权链接（建议无痕窗口打开）' }}
        </NButton>
        <div class="oauth-url-box">{{ flow.auth_url }}</div>
        <div class="modal-actions">
          <NButton :disabled="busy" @click="resetToStart">返回设置</NButton>
          <NButton :disabled="busy" @click="handleClose">关闭</NButton>
          <NButton type="primary" :loading="polling" @click="poll">检查授权结果</NButton>
        </div>
      </template>

      <template v-else>
        <label class="field">账号区域<NSelect v-model:value="region" :options="[{ label: '中国区', value: 'cn' }, { label: '国际区', value: 'intl' }]" :disabled="starting" /></label>
        <template v-if="region === 'cn'">
          <NCheckbox v-model:checked="forceLogin" :disabled="starting">先退出网页当前账号再登录（推荐，避免沿用旧账号快速登录）</NCheckbox>
        </template>
        <NAlert v-else type="info">国际区官方页面可能会自动沿用浏览器当前登录态；如需切换或新增账号，生成链接后建议复制到无痕/隐私窗口打开。</NAlert>
        <div class="modal-actions">
          <NButton :disabled="starting" @click="handleClose">取消</NButton>
          <NButton type="primary" :loading="starting" @click="start">创建授权链接</NButton>
        </div>
      </template>
    </div>
  </ModalPanel>
</template>
