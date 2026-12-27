<script setup lang="ts">
import { onScopeDispose, ref } from 'vue'
import { NAlert, NButton, NSelect } from 'naive-ui'
import ModalPanel from './ModalPanel.vue'
import Icon from './Icon.vue'
import { admin, api, messageOf } from '../lib/api'
import type { OAuthPoll, OAuthStart } from '../lib/contracts'
import { date } from '../lib/format'

const emit = defineEmits<{ changed: []; close: [] }>()
const region = ref('cn')
const flow = ref<OAuthStart>()
const waiting = ref(false)
const starting = ref(false)
const polling = ref(false)
const success = ref(false)
const error = ref('')
let timer: number | undefined
let controller: AbortController | undefined
function stop() { window.clearTimeout(timer); controller?.abort(); waiting.value = false }
async function start() {
  stop(); flow.value = undefined; error.value = ''; starting.value = true
  const request = new AbortController(); controller = request
  try {
    const result = await api<OAuthStart>(`${admin}/accounts/oauth/start`, { method: 'POST', body: { region: region.value }, signal: request.signal })
    const url = new URL(result.auth_url)
    if (url.protocol !== 'https:' || url.username || url.password) throw new Error('管理服务未返回有效的 HTTPS 授权链接。')
    flow.value = result
  } catch (failure) { if (!request.signal.aborted) error.value = messageOf(failure) }
  finally { starting.value = false }
}
async function poll() {
  const login = flow.value
  if (!login || polling.value || success.value) return
  window.clearTimeout(timer)
  if (login.expires_at && Date.parse(login.expires_at) <= Date.now()) {
    stop(); flow.value = undefined; error.value = '授权会话已过期，请重新创建。'; return
  }
  waiting.value = true; polling.value = true; error.value = ''
  const request = new AbortController(); controller = request
  try {
    const result = await api<OAuthPoll>(`${admin}/accounts/oauth/${encodeURIComponent(login.id)}/poll`, { method: 'POST', signal: request.signal })
    if (result.status === 'success') { stop(); success.value = true; flow.value = undefined; emit('changed') }
    else if (result.status === 'pending') timer = window.setTimeout(poll, 2500)
    else { stop(); flow.value = undefined; error.value = result.message || '授权失败或会话已过期，请重试。' }
  } catch (failure) { if (!request.signal.aborted) { stop(); error.value = messageOf(failure) } }
  finally { polling.value = false }
}
function beginWaiting() { if (!waiting.value) timer = window.setTimeout(poll, 1000) }
onScopeDispose(stop)
</script>

<template>
  <ModalPanel title="OAuth 授权接入" :busy="starting" @close="$emit('close')">
    <div class="form-stack">
      <p class="muted">选择账号所属区域后，在官方页面完成登录和授权。控制台不会要求输入上游账号密码。</p>
      <NAlert v-if="error" type="error">{{ error }}</NAlert>
      <NAlert v-if="success" type="success">授权完成，账号已接入网关。</NAlert>
      <template v-else-if="flow">
        <NAlert v-if="waiting" type="info">正在等待官方授权结果，可以在新标签页完成授权后返回这里。</NAlert>
        <p v-else class="muted">链接已就绪<span v-if="flow.expires_at">，有效至 {{ date(flow.expires_at) }}</span>。</p>
        <a class="oauth-link" :href="flow.auth_url" target="_blank" rel="noopener noreferrer" @click="beginWaiting">打开官方授权页面 <Icon name="external" :size="17" /></a>
        <div class="modal-actions"><NButton @click="$emit('close')">关闭</NButton><NButton :loading="polling" @click="poll">检查授权结果</NButton></div>
      </template>
      <template v-else>
        <label class="field">账号区域<NSelect v-model:value="region" :options="[{ label: '中国区', value: 'cn' }, { label: '国际区', value: 'intl' }]" :disabled="starting" /></label>
        <div class="modal-actions"><NButton :disabled="starting" @click="$emit('close')">取消</NButton><NButton type="primary" :loading="starting" @click="start">创建授权链接</NButton></div>
      </template>
      <div v-if="success" class="modal-actions"><NButton type="primary" @click="$emit('close')">完成</NButton></div>
    </div>
  </ModalPanel>
</template>
