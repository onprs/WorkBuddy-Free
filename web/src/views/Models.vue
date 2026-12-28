<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { NAlert, NButton, NInput, NSwitch } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import { admin, api, messageOf, useResource } from '../lib/api'
import type { Items, Model } from '../lib/contracts'
import { num, region } from '../lib/format'

const { data, error, loading, reload } = useResource((signal) => api<Items<Model>>(`${admin}/models`, { signal }))
const rows = computed(() => data.value?.items ?? [])
const search = ref('')
const problem = ref('')
const info = ref('')
const busy = ref('')
const aliasDraft = ref<Record<string, string>>({})
const visible = computed(() => {
  const query = search.value.trim().toLowerCase()
  return rows.value.filter((row) => !query || [row.id, row.name, row.alias, ...(row.regions ?? [])].some((value) => value?.toLowerCase().includes(query)))
})
async function patch(row: Model, payload: { enabled?: boolean; alias?: string }) {
  busy.value = row.id; problem.value = ''; info.value = ''
  try {
    await api(`${admin}/models`, { method: 'PATCH', body: { id: row.id, ...payload } })
    await reload()
    info.value = '模型设置已更新。'
  } catch (failure) { problem.value = messageOf(failure); await reload() }
  finally { busy.value = '' }
}
async function refresh() {
  busy.value = 'refresh'; problem.value = ''; info.value = ''
  try {
    const result = await api<{ items?: Model[] | null; failed?: string | number | Model[] }>(`${admin}/models/refresh`, { method: 'POST', body: {} })
    await reload()
    const count = result.items?.length ?? 0
    const failed = Array.isArray(result.failed) ? result.failed.length : Number(result.failed ?? 0)
    info.value = `模型目录已刷新，读取 ${num(count)} 个${failed ? `，${num(failed)} 项失败` : ''}。`
    if (failed) problem.value = '部分模型目录请求失败。'
  } catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
async function test(row: Model) {
  busy.value = row.id; problem.value = ''; info.value = ''
  try {
    const result = await api<{ ok: boolean; latency_ms: number }>(`${admin}/models/test`, { method: 'POST', body: { model: row.id } })
    info.value = result.ok ? `${row.id} 测试成功，响应耗时 ${num(result.latency_ms)} ms。` : `${row.id} 测试失败，响应耗时 ${num(result.latency_ms)} ms。`
    if (!result.ok) problem.value = info.value
  } catch (failure) { problem.value = messageOf(failure) }
  finally { busy.value = '' }
}
function saveAlias(row: Model) { const value = aliasDraft.value[row.id] ?? row.alias ?? ''; if (!busy.value && value !== (row.alias ?? '')) void patch(row, { alias: value }) }
onMounted(reload)
</script>

<template>
  <PageHead title="模型目录" description="查看网关发现的模型与能力，控制可路由模型及别名。">
    <NButton type="primary" :loading="busy === 'refresh'" @click="refresh"><template #icon><Icon name="refresh" :size="16" /></template>刷新模型</NButton>
  </PageHead>
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <NAlert v-if="problem" class="space-bottom" type="error" closable @close="problem = ''">{{ problem }}</NAlert>
  <NAlert v-if="info" class="space-bottom" type="success" closable @close="info = ''">{{ info }}</NAlert>
  <section v-if="data" class="panel">
    <header class="table-toolbar"><div class="toolbar-heading"><h2 class="toolbar-title">已发现模型</h2><p class="muted">数据来自当前网关模型目录。</p></div><NInput v-model:value="search" clearable class="search-field" placeholder="搜索模型名称或区域" :input-props="{ 'aria-label': '搜索模型' }"><template #prefix><Icon name="search" :size="16" /></template></NInput></header>
    <div v-if="visible.length" class="table-scroll"><table class="data-table models-table"><thead><tr><th>模型</th><th>上游标识</th><th>区域</th><th>账号数</th><th>上下文 / 输出</th><th>识图</th><th>推理</th><th>别名</th><th>网关路由</th><th class="col-actions">操作</th></tr></thead><tbody>
      <tr v-for="row in visible" :key="row.id"><td><strong>{{ row.name || row.id }}</strong></td><td class="break-text text-mono">{{ row.id }}</td><td>{{ (row.regions ?? []).map(region).join(' / ') || '—' }}</td><td>{{ num(row.account_count) }}</td><td>输入 {{ num(row.max_input_tokens) }}<small class="table-sub">输出 {{ num(row.max_output_tokens) }}</small></td><td><span class="badge" :class="row.supports_images ? 'good' : 'neutral'">{{ row.supports_images == null ? '未知' : row.supports_images ? '支持' : '不支持' }}</span></td><td><span class="badge" :class="row.reasoning ? 'good' : 'neutral'">{{ row.reasoning == null ? '未知' : row.reasoning ? '支持' : '不支持' }}</span></td><td><NInput :value="aliasDraft[row.id] ?? row.alias ?? ''" size="small" class="alias-input" placeholder="无别名" :disabled="!!busy" @update:value="aliasDraft[row.id] = $event" @blur="saveAlias(row)" @keyup.enter="saveAlias(row)" /></td><td><NSwitch :value="row.enabled" :disabled="!!busy" :aria-label="`切换模型 ${row.name || row.id} 路由`" @update:value="patch(row, { enabled: $event })" /></td><td class="col-actions"><NButton size="small" text type="primary" :disabled="!!busy" :loading="busy === row.id" @click="test(row)">测试</NButton></td></tr>
    </tbody></table></div>
    <EmptyState v-else :title="search ? '没有匹配的模型' : '还没有可用模型'" description="可从已接入账号刷新上游模型目录。" icon="layers" />
    <footer class="table-foot">显示 {{ visible.length }} 个模型 · 共 {{ rows.length }} 个</footer>
  </section>
</template>
