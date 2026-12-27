<script setup lang="ts">
import { NAlert, NButton } from 'naive-ui'
defineProps<{ error: string; loading: boolean; loaded: boolean }>()
defineEmits<{ retry: [] }>()
</script>
<template>
  <NAlert v-if="error" class="space-bottom" type="error" title="读取失败"><div class="inline-feedback"><span>{{ error }}</span><NButton size="tiny" secondary @click="$emit('retry')">重试</NButton></div></NAlert>
  <div v-else-if="loading && !loaded" class="panel loading-state" role="status">正在读取数据…</div>
</template>
