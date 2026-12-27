<script setup lang="ts">
import Icon from './Icon.vue'
withDefaults(defineProps<{ title: string; description?: string; icon?: string }>(), { icon: 'inbox' })
</script>
<template>
  <div class="empty-state"><span class="empty-icon"><Icon :name="icon" :size="21" /></span><strong>{{ title }}</strong><p v-if="description">{{ description }}</p><slot /></div>
</template>
