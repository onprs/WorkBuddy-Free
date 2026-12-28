<script setup lang="ts">
import { ref } from 'vue'
import { NAlert, NButton, NInput } from 'naive-ui'
import BrandMark from '../components/BrandMark.vue'
import Icon from '../components/Icon.vue'
import { api, messageOf, sessionPath } from '../lib/api'
import type { Session } from '../lib/contracts'

const props = defineProps<{ initialized: boolean; dark: boolean; notice: string }>()
const emit = defineEmits<{ done: [session: Session]; theme: [] }>()
const token = ref('')
const password = ref('')
const confirmation = ref('')
const error = ref('')
const busy = ref(false)
async function submit() {
  if (busy.value) return
  error.value = ''
  if (!password.value || (!props.initialized && !token.value.trim())) { error.value = '请填写所有必填字段。'; return }
  if (!props.initialized && password.value !== confirmation.value) { error.value = '两次输入的密码不一致。'; return }
  busy.value = true
  try {
    await api(`${sessionPath}/${props.initialized ? 'login' : 'setup'}`, {
      method: 'POST', body: props.initialized ? { password: password.value } : { token: token.value.trim(), password: password.value },
    })
    emit('done', await api<Session>(sessionPath))
  } catch (failure) { error.value = messageOf(failure) }
  finally { password.value = ''; confirmation.value = ''; token.value = ''; busy.value = false }
}
</script>

<template>
  <main class="auth-layout">
    <div class="auth-brand"><BrandMark /><span><b>WorkBuddy</b><small>网关控制台</small></span></div>
    <button class="icon-button auth-theme" :aria-label="dark ? '切换到浅色主题' : '切换到深色主题'" @click="$emit('theme')"><Icon :name="dark ? 'sun' : 'moon'" /></button>
    <div class="auth-box panel">
      <div class="auth-icon"><Icon name="shield" :size="24" /></div>
      <h1>{{ initialized ? '登录控制台' : '初始化管理员' }}</h1>
      <p class="muted">{{ initialized ? '使用管理员密码进入网关控制台。' : '首次运行时，请用部署时生成的初始化令牌设置管理员密码。' }}</p>
      <NAlert v-if="error" type="error" class="space-bottom">{{ error }}</NAlert>
      <NAlert v-else-if="notice" type="info" class="space-bottom">{{ notice }}</NAlert>
      <form class="form-stack" @submit.prevent="submit">
        <label v-if="!initialized" class="field">初始化令牌<NInput v-model:value="token" type="password" :input-props="{ autocomplete: 'off' }" placeholder="输入一次性令牌" /></label>
        <label class="field">{{ initialized ? '管理员密码' : '设置管理员密码（12–72 位）' }}<NInput v-model:value="password" type="password" :input-props="{ autocomplete: initialized ? 'current-password' : 'new-password' }" :placeholder="initialized ? '输入管理员密码' : '输入 12–72 位管理员密码'" /></label>
        <label v-if="!initialized" class="field">确认密码<NInput v-model:value="confirmation" type="password" :input-props="{ autocomplete: 'new-password' }" placeholder="再次输入密码" /></label>
        <NButton block type="primary" attr-type="submit" size="large" :loading="busy">{{ initialized ? '登录' : '完成初始化' }}</NButton>
      </form>
    </div>
  </main>
</template>
