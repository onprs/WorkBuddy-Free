<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { NAlert, NButton, NConfigProvider, NSpin, darkTheme, dateZhCN, zhCN } from 'naive-ui'
import type { GlobalThemeOverrides } from 'naive-ui'
import Shell from './components/Shell.vue'
import Auth from './views/Auth.vue'
import { api, messageOf, sessionExpired, sessionPath, useResource } from './lib/api'
import type { Session } from './lib/contracts'

function initialTheme() {
  try {
    const stored = localStorage.getItem('wg-theme')
    if (stored === 'light' || stored === 'dark') return stored
  } catch { /* 隐私模式下仍允许切换。 */ }
  return matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light'
}
const theme = ref(initialTheme())
watch(theme, (value) => {
  document.documentElement.dataset.theme = value
  try { localStorage.setItem('wg-theme', value) } catch { /* 仅保留当前会话选择。 */ }
}, { immediate: true })
const dark = computed(() => theme.value === 'dark')
const overrides = computed<GlobalThemeOverrides>(() => ({ common: {
  primaryColor: dark.value ? '#71debe' : '#177a66',
  primaryColorHover: dark.value ? '#9aebd3' : '#226f63',
  primaryColorPressed: dark.value ? '#59c7a8' : '#13584c',
  primaryColorSuppl: dark.value ? '#71debe' : '#177a66',
  borderRadius: '8px', fontFamily: 'inherit',
} }))
function toggleTheme() { theme.value = dark.value ? 'light' : 'dark' }
const { data: session, error, loading, reload } = useResource((signal) => api<Session>(sessionPath, { signal }))
const logoutError = ref('')
const notice = ref('')
const signingOut = ref(false)
function expire() {
  if (!session.value?.authenticated) return
  session.value = { initialized: true, authenticated: false }
  notice.value = '管理会话已过期，请重新登录。'
  void reload()
}
async function logout() {
  signingOut.value = true
  logoutError.value = ''
  try {
    await api(sessionPath, { method: 'DELETE' })
    session.value = { initialized: true, authenticated: false }
    notice.value = ''
  } catch (failure) { logoutError.value = messageOf(failure) }
  finally { signingOut.value = false }
}
onMounted(() => { sessionExpired.addEventListener('expired', expire); void reload() })
onUnmounted(() => sessionExpired.removeEventListener('expired', expire))
</script>

<template>
  <NConfigProvider :theme="dark ? darkTheme : null" :theme-overrides="overrides" :locale="zhCN" :date-locale="dateZhCN" class="app-provider">
    <Shell v-if="session?.authenticated" :dark="dark" :signing-out="signingOut" :error="logoutError" @theme="toggleTheme" @logout="logout" />
    <Auth v-else-if="session && !error" :initialized="session.initialized" :dark="dark" :notice="notice" @theme="toggleTheme" @done="(value) => { session = value; notice = '' }" />
    <main v-else class="app-bootstrap" aria-live="polite">
      <div v-if="error" class="panel bootstrap-error">
        <NAlert type="error" title="无法读取管理会话">{{ error }}</NAlert>
        <NButton @click="reload">重试</NButton>
      </div>
      <NSpin v-else :show="loading"><div class="bootstrap-label">正在连接管理服务…</div></NSpin>
    </main>
  </NConfigProvider>
</template>
