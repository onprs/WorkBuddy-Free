<script setup lang="ts">
import { computed, onMounted } from 'vue'
import { NButton } from 'naive-ui'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import PageHead from '../components/PageHead.vue'
import ResourceStatus from '../components/ResourceStatus.vue'
import TrendChart from '../components/TrendChart.vue'
import { admin, api, useResource } from '../lib/api'
import type { Dashboard } from '../lib/contracts'
import { amount, date, duration, logError, num } from '../lib/format'

const { data, error, loading, reload } = useResource((signal) => api<Dashboard>(`${admin}/dashboard`, { signal }))
const trend = computed(() => data.value?.trend ?? [])
const models = computed(() => [...(data.value?.models ?? [])].sort((a, b) => b.requests - a.requests).slice(0, 5))
const errors = computed(() => data.value?.errors ?? [])
const metrics = computed(() => {
  const d = data.value
  const state = error.value ? '读取失败' : loading.value ? '正在读取' : '等待数据'
  return [
    { label: '可用账号', icon: 'users', color: 'mint', value: num(d?.accounts_available), hint: d ? `共 ${num(d.accounts_total)} 个已接入账号` : state },
    { label: '当前并发', icon: 'gauge', color: 'blue', value: num(d?.concurrency), hint: d ? '正在处理的模型请求' : state },
    { label: '请求总数', icon: 'pulse', color: 'purple', value: num(d?.requests), hint: d ? '网关记录的请求' : state },
    {
      label: '剩余额度', icon: 'coins', color: 'amber', value: amount(d?.quota_remaining, d?.quota_unit),
      hint: d
        ? (d.quota_remaining == null
          ? '暂无上游额度数据'
          : (d.quota_covered_accounts != null && d.accounts_available > 0
            ? `已同步 ${num(d.quota_covered_accounts)} / ${num(d.accounts_available)} 个可用账号`
            : '上游报告的可用额度'))
        : state,
    },
  ]
})
const counters = computed(() => {
  const d = data.value
  return [
    { label: '请求成功率', value: d?.success_rate == null ? '—' : `${num(d.success_rate * 100)}%` },
    { label: '平均首字延迟', value: duration(d?.average_ttft_ms) },
    { label: 'Token 用量', value: num(d?.total_tokens), caption: `输入 ${num(d?.input_tokens)} · 输出 ${num(d?.output_tokens)}` },
  ]
})
onMounted(reload)
</script>

<template>
  <PageHead title="运行概览" description="查看网关的账号状态、请求流量和使用情况。">
    <NButton :loading="loading" @click="reload"><template #icon><Icon name="refresh" :size="16" /></template>刷新数据</NButton>
  </PageHead>
  <ResourceStatus :error="error" :loading="loading" :loaded="!!data" @retry="reload" />
  <div v-if="data" class="dashboard">
    <section class="metric-grid" aria-label="网关指标">
      <article v-for="metric in metrics" :key="metric.label" class="panel metric" :title="metric.label">
        <div class="metric-top"><span>{{ metric.label }}</span><span class="metric-icon" :class="metric.color"><Icon :name="metric.icon" :size="19" /></span></div>
        <p class="metric-value">{{ metric.value }}</p><p class="metric-hint">{{ metric.hint }}</p>
      </article>
    </section>
    <div class="dashboard-grid">
      <section class="panel dashboard-panel">
        <header class="panel-head"><div><h2>请求趋势</h2><p>按小时汇总网关记录的请求量</p></div><div class="chart-legend"><i></i>请求数</div></header>
        <TrendChart v-if="trend.length" :points="trend" />
        <EmptyState v-else title="暂无趋势数据" description="请求经过网关后，将在此显示按小时汇总的数据。" icon="chart" />
        <div class="chart-stats"><div v-for="counter in counters" :key="counter.label"><span>{{ counter.label }}</span><strong>{{ counter.value }}</strong><small v-if="counter.caption">{{ counter.caption }}</small></div></div>
      </section>
      <section class="panel dashboard-panel model-panel">
        <header class="panel-head"><div><h2>模型用量</h2><p>按请求量排列的常用模型</p></div><span class="panel-icon"><Icon name="layers" :size="18" /></span></header>
        <div v-if="models.length" class="model-rank">
          <div v-for="(model, i) in models" :key="model.model" class="model-rank-item">
            <span class="rank">{{ String(i + 1).padStart(2, '0') }}</span><div><strong>{{ model.model }}</strong><small>Token {{ num(model.total_tokens) }}</small></div><b>{{ num(model.requests) }} 次</b>
          </div>
        </div>
        <EmptyState v-else title="暂无模型用量" description="还没有记录到模型调用。" icon="layers" />
        <div class="dashboard-panel-foot"><a class="text-link" href="#/models">查看模型目录 <Icon name="arrow" :size="15" /></a></div>
      </section>
    </div>
    <section class="panel recent-errors">
      <header class="panel-head"><div><h2>最近错误</h2><p>查看网关最近记录的失败请求</p></div><a class="text-link" href="#/logs">全部日志 <Icon name="arrow" :size="15" /></a></header>
      <div v-if="errors.length" class="table-scroll"><table class="data-table"><thead><tr><th>时间</th><th>模型</th><th>状态</th><th>错误详情</th></tr></thead><tbody><tr v-for="log in errors" :key="log.request_id"><td>{{ date(log.started_at) }}</td><td>{{ log.model || '—' }}</td><td><span class="badge bad">{{ log.status }}</span></td><td class="break-text">{{ logError(log) || '—' }}</td></tr></tbody></table></div>
      <EmptyState v-else title="暂无错误记录" icon="check" />
    </section>
    <aside v-if="data.accounts_total === 0" class="onboarding"><span class="metric-icon mint"><Icon name="users" /></span><div><strong>接入第一个账号</strong><p>可通过官方 OAuth 授权或从 JSON 导入已有凭据。</p></div><a class="text-link" href="#/accounts">前往账号管理 <Icon name="arrow" :size="15" /></a></aside>
  </div>
</template>
