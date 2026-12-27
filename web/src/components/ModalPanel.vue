<script setup lang="ts">
import { NModal } from 'naive-ui'
withDefaults(defineProps<{ title: string; busy?: boolean; wide?: boolean }>(), { busy: false, wide: false })
defineEmits<{ close: [] }>()
</script>
<template>
  <NModal :show="true" preset="card" :title="title" :closable="!busy" :close-on-esc="!busy" :mask-closable="!busy" class="modal-panel" :class="{ 'modal-wide': wide }" @update:show="(show) => { if (!show) $emit('close') }">
    <slot />
  </NModal>
</template>
