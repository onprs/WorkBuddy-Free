<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { NAlert, NButton, NInputNumber, NSelect } from 'naive-ui'
import Icon from '../components/Icon.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { Items, Proxy, Settings } from '../lib/contracts'

const settings = useResource((signal) => api<Settings>(`${admin}/settings`, { signal }))
const proxyList = useResource((signal) => api<Items<Proxy>>(`${admin}/proxies`, { signal }))
const draft = reactive<Settings>({ strategy: 'round_robin', global_concurrency: 1, account_concurrency: 1, request_timeout_seconds: 30, refresh_interval_seconds: 300, log_retention_days: 30, global_proxy_id: '' })
const dirty = ref(false)
const busy = ref(false)
const errorMessage = ref('')
const success = ref('')
watch(settings.data, (value) => { if (value) { Object.assign(draft, value); dirty.value = false } }, { immediate: true })
const proxyOptions = computed(() => [{ label: '不使用全局代理', value: '' }, ...(proxyList.data.value?.items ?? []).map((item) => ({ label: item.name, value: item.id }))])
function changed() { dirty.value = true; errorMessage.value = ''; success.value = '' }
async function save() {
  if (busy.value || !dirty.value) return
  busy.value = true; errorMessage.value = ''; success.value = ''
  try {
    const result = await api<Settings>(`${admin}/settings`, { method: 'PATCH', body: { ...draft } })
    Object.assign(draft, result); settings.data.value = result; dirty.value = false; success.value = '系统设置已保存。'
  } catch (failure) { errorMessage.value = messageOf(failure) }
  finally { busy.value = false }
}
function discard() { if (settings.data.value) Object.assign(draft, settings.data.value); dirty.value = false; errorMessage.value = ''; success.value = '' }
onMounted(() => { void settings.reload(); void proxyList.reload() })
</script>

<template>
  <PageHead title="系统设置" description="调整账号调度、请求超时、凭据刷新和日志保留策略。"><NButton type="primary" :disabled="!dirty" :loading="busy" @click="save"><template #icon><Icon name="check" :size="16" /></template>保存设置</NButton></PageHead>
  <ResourceStatus :error="settings.error.value" :loading="settings.loading.value" :loaded="!!settings.data.value" @retry="settings.reload" />
  <template v-if="settings.data.value">
    <NAlert v-if="errorMessage" class="space-bottom" type="error">{{ errorMessage }}</NAlert><NAlert v-if="success" class="space-bottom" type="success">{{ success }}</NAlert>
    <form class="settings-stack" @submit.prevent="save">
      <section class="panel settings-section"><header class="section-title"><span class="metric-icon mint"><Icon name="pulse" /></span><div><h2>请求调度</h2><p>配置账号选择和并发上限。</p></div></header><div class="settings-grid"><label class="field">调度策略<NSelect v-model:value="draft.strategy" :options="[{ label: '轮询（Round Robin）', value: 'round_robin' }, { label: '最少并发（Least Connections）', value: 'least_connections' }]" :disabled="busy" @update:value="changed" /></label><label class="field">全局并发上限<NInputNumber v-model:value="draft.global_concurrency" :min="1" :step="1" :precision="0" :disabled="busy" @update:value="changed" /><small>同时处理的全局请求上限</small></label><label class="field">单账号并发上限<NInputNumber v-model:value="draft.account_concurrency" :min="1" :step="1" :precision="0" :disabled="busy" @update:value="changed" /><small>单个账号可承载的请求上限</small></label><label class="field">全局出站代理<NSelect v-model:value="draft.global_proxy_id" :options="proxyOptions" :loading="proxyList.loading.value" :disabled="busy || proxyList.loading.value" @update:value="changed" /><small>单个账号可在账号编辑中覆盖此设置</small></label></div><NAlert v-if="proxyList.error.value" type="warning" class="space-top">无法读取代理列表：{{ proxyList.error.value }}。仍可保留当前设置。</NAlert></section>
      <section class="panel settings-section"><header class="section-title"><span class="metric-icon blue"><Icon name="clock" /></span><div><h2>请求与刷新</h2><p>配置 API 请求和凭据维护周期。</p></div></header><div class="settings-grid"><label class="field">请求超时<NInputNumber :min="1" :step="1" :precision="0" :value="draft.request_timeout_seconds" :disabled="busy" @update:value="(value) => { if (value != null) { draft.request_timeout_seconds = value; changed() } }" /><small>秒</small></label><label class="field">凭据刷新间隔<NInputNumber :min="0" :step="30" :precision="0" :value="draft.refresh_interval_seconds" :disabled="busy" @update:value="(value) => { if (value != null) { draft.refresh_interval_seconds = value; changed() } }" /><small>秒</small></label><label class="field">请求日志保留期<NInputNumber :min="0" :step="1" :precision="0" :value="draft.log_retention_days" :disabled="busy" @update:value="(value) => { if (value != null) { draft.log_retention_days = value; changed() } }" /><small>天</small></label></div></section>
      <div class="settings-bottom"><span v-if="dirty" class="unsaved">有未保存的更改</span><NButton v-if="dirty" :disabled="busy" @click="discard">放弃更改</NButton><NButton type="primary" attr-type="submit" :disabled="!dirty" :loading="busy">保存设置</NButton></div>
    </form>
  </template>
</template>
