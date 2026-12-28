<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { NAlert, NButton, NInput, NInputNumber, NSelect, NSwitch } from 'naive-ui'
import Icon from '../components/Icon.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { Items, Proxy, Settings } from '../lib/contracts'

const settings = useResource((signal) => api<Settings>(`${admin}/settings`, { signal }))
const proxyList = useResource((signal) => api<Items<Proxy>>(`${admin}/proxies`, { signal }))
const draft = reactive<Settings>({
  strategy: 'round_robin', sticky_mode: 'failover', global_concurrency: 1, account_concurrency: 1,
  request_timeout_seconds: 30, refresh_interval_seconds: 300, log_retention_days: 30, global_proxy_id: '',
  auto_checkin_enabled: true, checkin_window_start: '08:00', checkin_window_end: '09:30', checkin_retry_end: '10:00',
  auto_welfare_enabled: false, auto_quota_sync_enabled: true,
  protocol_compat_mode: false, protocol_reasoning_passthrough: false, downgrade_forced_tool_choice: false,
})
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
      <section class="panel settings-section"><header class="section-title"><span class="metric-icon mint"><Icon name="pulse" :size="18" /></span><div><h2>请求调度</h2><p>配置账号选择、会话粘性和并发上限。</p></div></header><div class="settings-grid"><label class="field">调度策略<NSelect v-model:value="draft.strategy" :options="[{ label: '轮询（Round Robin）', value: 'round_robin' }, { label: '最少并发（Least Connections）', value: 'least_connections' }, { label: '最早到期优先（Expiry First）', value: 'expiry_first' }, { label: '按剩余积分加权（Quota Weighted）', value: 'quota_weighted' }]" :disabled="busy" @update:value="changed" /><small>多账号可用时的请求分配方式</small></label><label class="field">粘性会话模式<NSelect v-model:value="draft.sticky_mode" :options="[{ label: '故障自动切换（Failover）', value: 'failover' }, { label: '严格保持绑定（Strict）', value: 'strict' }]" :disabled="busy" @update:value="changed" /><small>原绑定账号失效、停用或额度耗尽时的处理方式</small></label><label class="field">全局并发上限<NInputNumber v-model:value="draft.global_concurrency" :min="1" :max="1024" :step="1" :precision="0" :disabled="busy" @update:value="changed" /><small>同时处理的全局请求上限（1–1024）</small></label><label class="field">单账号并发上限<NInputNumber v-model:value="draft.account_concurrency" :min="1" :max="draft.global_concurrency" :step="1" :precision="0" :disabled="busy" @update:value="changed" /><small>单个账号可承载的请求上限（不超过全局上限）</small></label><label class="field">全局出站代理<NSelect v-model:value="draft.global_proxy_id" :options="proxyOptions" :loading="proxyList.loading.value" :disabled="busy || proxyList.loading.value" @update:value="changed" /><small>单个账号可在账号编辑中覆盖此设置</small></label></div><NAlert v-if="proxyList.error.value" type="warning" class="space-top">无法读取代理列表：{{ proxyList.error.value }}。仍可保留当前设置。</NAlert></section>
      <section class="panel settings-section">
        <header class="section-title"><span class="metric-icon blue"><Icon name="clock" :size="18" /></span><div><h2>请求与刷新</h2><p>配置 API 请求超时、凭据维护和日志留存周期。</p></div></header>
        <div class="settings-grid-3">
          <label class="field">请求超时<NInputNumber :min="5" :max="3600" :step="1" :precision="0" :value="draft.request_timeout_seconds" :disabled="busy" @update:value="(value) => { if (value != null) { draft.request_timeout_seconds = value; changed() } }"><template #suffix>秒</template></NInputNumber><small>单次上游模型请求的最长等待时间（5–3600 秒）</small></label>
          <label class="field">凭据刷新间隔<NInputNumber :min="15" :max="86400" :step="15" :precision="0" :value="draft.refresh_interval_seconds" :disabled="busy" @update:value="(value) => { if (value != null) { draft.refresh_interval_seconds = value; changed() } }"><template #suffix>秒</template></NInputNumber><small>定时检查并刷新临近过期凭据（15–86400 秒）</small></label>
          <label class="field">请求日志保留期<NInputNumber :min="1" :max="365" :step="1" :precision="0" :value="draft.log_retention_days" :disabled="busy" @update:value="(value) => { if (value != null) { draft.log_retention_days = value; changed() } }"><template #suffix>天</template></NInputNumber><small>超期请求日志将自动清理（1–365 天）</small></label>
        </div>
      </section>
      <section class="panel settings-section">
        <header class="section-title"><span class="metric-icon purple"><Icon name="layers" :size="18" /></span><div><h2>协议兼容与思考输出</h2><p>控制 /v1/messages 与 /v1/responses 的客户端兼容策略与推理过程映射。</p></div></header>
        <div class="switch-grid">
          <div class="switch-field"><span>启用协议兼容模式</span><NSwitch v-model:value="draft.protocol_compat_mode" :disabled="busy" @update:value="changed" /></div>
          <div class="switch-field"><span>透传推理思考内容</span><NSwitch v-model:value="draft.protocol_reasoning_passthrough" :disabled="busy" @update:value="changed" /></div>
          <div class="switch-field"><span>强制指定工具降级为 required</span><NSwitch v-model:value="draft.downgrade_forced_tool_choice" :disabled="busy" @update:value="changed" /></div>
        </div>
      </section>
      <section class="panel settings-section">
        <header class="section-title"><span class="metric-icon amber"><Icon name="coins" :size="18" /></span><div><h2>每日签到与额度同步</h2><p>按北京时间窗口为个人账号自动错峰签到并同步积分。</p></div></header>
        <div class="switch-grid">
          <div class="switch-field"><span>开启每日自动签到</span><NSwitch v-model:value="draft.auto_checkin_enabled" :disabled="busy" @update:value="changed" /></div>
          <div class="switch-field"><span>定期自动同步额度</span><NSwitch v-model:value="draft.auto_quota_sync_enabled" :disabled="busy" @update:value="changed" /></div>
          <div class="switch-field"><span>中国区成长福利维护</span><NSwitch v-model:value="draft.auto_welfare_enabled" :disabled="busy" @update:value="changed" /></div>
        </div>
        <div class="settings-grid-3">
          <label class="field">主窗口开始（北京时间）<NInput v-model:value="draft.checkin_window_start" placeholder="08:00" :disabled="busy" @update:value="changed" /><small>每日在该时段内为每个账号分配随机签到时刻</small></label>
          <label class="field">主窗口结束（北京时间）<NInput v-model:value="draft.checkin_window_end" placeholder="09:30" :disabled="busy" @update:value="changed" /><small>主窗口未触发或失败后进入重试窗口</small></label>
          <label class="field">重试窗口截止（北京时间）<NInput v-model:value="draft.checkin_retry_end" placeholder="10:00" :disabled="busy" @update:value="changed" /><small>失败账号在重试窗口内最多自动重试一次</small></label>
        </div>
      </section>
      <div class="settings-bottom"><span v-if="dirty" class="unsaved">有未保存的更改</span><NButton v-if="dirty" :disabled="busy" @click="discard">放弃更改</NButton><NButton type="primary" attr-type="submit" :disabled="!dirty" :loading="busy">保存设置</NButton></div>
    </form>
  </template>
</template>
