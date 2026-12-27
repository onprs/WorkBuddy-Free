<script setup lang="ts">
import { computed } from 'vue'
import { num } from '../lib/format'
import type { Hour } from '../lib/contracts'

const props = defineProps<{ points: Hour[] }>()
const peak = computed(() => {
  const max = props.points.reduce((value, row) => Math.max(value, row.requests), 0)
  if (max <= 4) return 4
  const unit = 10 ** Math.floor(Math.log10(max / 4))
  return Math.ceil(max / (unit * 4)) * unit * 4
})
const ticks = computed(() => [4, 3, 2, 1, 0].map((n) => peak.value * n / 4))
const plot = computed(() => props.points.map((row, i) => ({
  x: props.points.length === 1 ? 300 : i * 600 / (props.points.length - 1),
  y: 180 - 172 * row.requests / peak.value,
})))
const line = computed(() => plot.value.map(({ x, y }) => `${x.toFixed(2)},${y.toFixed(2)}`).join(' '))
const labels = computed(() => {
  const count = props.points.length
  const indices = [...new Set([0, ...[1, 2, 3, 4].map((n) => Math.round((count - 1) * n / 4))])]
  return indices.map((i) => props.points[i]?.hour ?? '')
})
function hourLabel(value: string) {
  const iso = /^\d{4}-\d{2}-\d{2}[T ](\d{2}:\d{2})/.exec(value)
  if (!iso) return value
  const local = new Date(value)
  return Number.isNaN(local.getTime()) ? iso[1] : local.toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false })
}
</script>

<template>
  <div class="chart" role="img" :aria-label="`请求趋势：${points.length} 个时段，峰值 ${num(Math.max(...points.map((point) => point.requests)))} 次`">
    <div class="chart-y" aria-hidden="true"><span v-for="tick in ticks" :key="tick">{{ num(tick) }}</span></div>
    <div class="chart-plot">
      <svg viewBox="0 0 600 184" preserveAspectRatio="none" aria-hidden="true">
        <defs><linearGradient id="area-shade" x1="0" x2="0" y1="0" y2="1" gradientUnits="objectBoundingBox"><stop offset="0" stop-color="var(--accent)" stop-opacity=".19"/><stop offset="1" stop-color="var(--accent)" stop-opacity=".02"/></linearGradient></defs>
        <path v-for="y in [8, 51, 94, 137, 180]" :key="y" :d="`M0 ${y}H600`" vector-effect="non-scaling-stroke" stroke="var(--line)" stroke-dasharray="4 4" />
        <polygon v-if="plot.length > 1" :points="`0,180 ${line} 600,180`" fill="url(#area-shade)" />
        <polyline :points="line" fill="none" stroke="var(--accent)" stroke-width="2.3" vector-effect="non-scaling-stroke" stroke-linejoin="round" />
        <circle v-for="(point, i) in plot.length <= 1 ? plot : []" :key="i" :cx="point.x" :cy="point.y" r="3" fill="var(--accent)" />
      </svg>
      <div class="chart-x" aria-hidden="true"><span v-for="(label, i) in labels" :key="i" :title="label">{{ hourLabel(label) }}</span></div>
    </div>
  </div>
</template>
