<script setup lang="ts">
import { computed, onMounted, onUnmounted, provide, ref, watch } from 'vue'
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
const overrides = computed<GlobalThemeOverrides>(() => ({
  common: {
    primaryColor: dark.value ? '#71debe' : '#177a66',
    primaryColorHover: dark.value ? '#9aebd3' : '#1f8a74',
    primaryColorPressed: dark.value ? '#59c7a8' : '#135e4f',
    primaryColorSuppl: dark.value ? '#71debe' : '#177a66',
    borderRadius: '8px',
    borderRadiusSmall: '6px',
    fontFamily: 'inherit',
    fontSize: '13.5px',
    fontSizeMini: '12px',
    fontSizeTiny: '12px',
    fontSizeSmall: '12.5px',
    fontSizeMedium: '13.5px',
    fontSizeLarge: '14.5px',
    heightSmall: '30px',
    heightMedium: '36px',
    heightLarge: '40px',
    bodyColor: dark.value ? '#111416' : '#f5f6f8',
    cardColor: dark.value ? '#191d20' : '#ffffff',
    modalColor: dark.value ? '#191d20' : '#ffffff',
    popoverColor: dark.value ? '#202528' : '#ffffff',
    inputColor: dark.value ? '#14181b' : '#ffffff',
    borderColor: dark.value ? '#2f383c' : '#e2e6ec',
    textColorBase: dark.value ? '#e4eceb' : '#1f252d',
    textColor1: dark.value ? '#e4eceb' : '#1f252d',
    textColor2: dark.value ? '#b6c3c1' : '#4d5a68',
    textColor3: dark.value ? '#859592' : '#737f8c',
  },
  Button: {
    heightSmall: '30px',
    heightMedium: '36px',
    heightLarge: '40px',
    fontSizeTiny: '12px',
    fontSizeSmall: '12.5px',
    fontSizeMedium: '13px',
    fontSizeLarge: '14px',
    fontWeight: '500',
    paddingSmall: '0 11px',
    paddingMedium: '0 14px',
    paddingLarge: '0 18px',
    iconSizeSmall: '15px',
    iconSizeMedium: '16px',
  },
  Input: {
    heightSmall: '30px',
    heightMedium: '36px',
    fontSizeSmall: '12.5px',
    fontSizeMedium: '13.5px',
    paddingSmall: '0 10px',
    paddingMedium: '0 12px',
    border: dark.value ? '1px solid #2f383c' : '1px solid #dde2e8',
    borderHover: dark.value ? '1px solid #49575c' : '1px solid #b8c2ce',
  },
  Select: {
    peers: {
      InternalSelection: {
        heightSmall: '30px',
        heightMedium: '36px',
        fontSizeSmall: '12.5px',
        fontSizeMedium: '13.5px',
        border: dark.value ? '1px solid #2f383c' : '1px solid #dde2e8',
        borderHover: dark.value ? '1px solid #49575c' : '1px solid #b8c2ce',
      },
    },
  },
  Card: {
    titleFontSizeMedium: '16px',
    titleFontWeight: '650',
    paddingMedium: '18px 20px',
  },
  Alert: {
    fontSize: '13px',
    titleFontSize: '13.5px',
    padding: '11px 14px',
  },
  Checkbox: {
    borderRadius: '4px',
  },
}))
function toggleTheme() { theme.value = dark.value ? 'light' : 'dark' }
const { data: session, error, loading, reload } = useResource((signal) => api<Session>(sessionPath, { signal }))
const authRequired = computed(() => session.value?.auth_required !== false)
provide('authRequired', authRequired)
const logoutError = ref('')
const notice = ref('')
const signingOut = ref(false)
function expire() {
  if (!authRequired.value || !session.value?.authenticated) return
  session.value = { initialized: true, authenticated: false, auth_required: true }
  notice.value = '管理会话已过期，请重新登录。'
  void reload()
}
async function logout() {
  if (!authRequired.value) return
  signingOut.value = true
  logoutError.value = ''
  try {
    await api(sessionPath, { method: 'DELETE' })
    session.value = { initialized: true, authenticated: false, auth_required: true }
    notice.value = ''
  } catch (failure) { logoutError.value = messageOf(failure) }
  finally { signingOut.value = false }
}
onMounted(() => { sessionExpired.addEventListener('expired', expire); void reload() })
onUnmounted(() => sessionExpired.removeEventListener('expired', expire))
</script>

<template>
  <NConfigProvider :theme="dark ? darkTheme : null" :theme-overrides="overrides" :locale="zhCN" :date-locale="dateZhCN" class="app-provider">
    <Shell v-if="session?.authenticated" :dark="dark" :auth-required="authRequired" :signing-out="signingOut" :error="logoutError" @theme="toggleTheme" @logout="logout" />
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
