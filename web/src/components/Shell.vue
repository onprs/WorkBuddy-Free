<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref } from 'vue'
import { NAlert } from 'naive-ui'
import BrandMark from './BrandMark.vue'
import Icon from './Icon.vue'
import Dashboard from '../views/Dashboard.vue'

const props = defineProps<{ dark: boolean; authRequired: boolean; signingOut: boolean; error: string }>()
defineEmits<{ theme: []; logout: [] }>()
const navigation = [
  { id: 'overview', label: '运行概览', icon: 'grid', group: '工作台', component: Dashboard },
  { id: 'accounts', label: '账号管理', icon: 'users', group: '工作台', component: defineAsyncComponent(() => import('../views/Accounts.vue')) },
  { id: 'models', label: '模型目录', icon: 'layers', group: '工作台', component: defineAsyncComponent(() => import('../views/Models.vue')) },
  { id: 'logs', label: '请求日志', icon: 'logs', group: '工作台', component: defineAsyncComponent(() => import('../views/Logs.vue')) },
  { id: 'proxies', label: '网络代理', icon: 'globe', group: '配置', component: defineAsyncComponent(() => import('../views/Proxies.vue')) },
  { id: 'keys', label: 'API 密钥', icon: 'key', group: '配置', component: defineAsyncComponent(() => import('../views/Keys.vue')) },
  { id: 'settings', label: '系统设置', icon: 'settings', group: '配置', component: defineAsyncComponent(() => import('../views/Settings.vue')) },
]
const route = ref(location.hash)
const active = computed(() => navigation.find((page) => `#/${page.id}` === route.value) ?? navigation[0])
const drawer = ref(false)
function sync() { route.value = location.hash; drawer.value = false; window.scrollTo(0, 0) }
function dismiss(event: KeyboardEvent) { if (event.key === 'Escape') drawer.value = false }
onMounted(() => { window.addEventListener('hashchange', sync); window.addEventListener('keydown', dismiss) })
onUnmounted(() => { window.removeEventListener('hashchange', sync); window.removeEventListener('keydown', dismiss) })
</script>

<template>
  <div class="shell">
    <button v-if="drawer" class="nav-backdrop" aria-label="关闭导航" @click="drawer = false"></button>
    <aside id="navigation" class="sidebar" :class="{ 'sidebar-open': drawer }">
      <a href="#/overview" class="brand" @click="drawer = false"><BrandMark /><span><b>WorkBuddy</b><small>网关控制台</small></span></a>
      <nav aria-label="主导航" class="side-nav">
        <div v-for="group in ['工作台', '配置']" :key="group" class="nav-group">
          <div class="nav-label">{{ group }}</div>
          <a v-for="page in navigation.filter((entry) => entry.group === group)" :key="page.id" :href="`#/${page.id}`" :aria-current="page.id === active.id ? 'page' : undefined" class="nav-link" :class="{ 'nav-active': page.id === active.id }" @click="drawer = false">
            <Icon :name="page.icon" :size="17" />{{ page.label }}<span v-if="page.id === active.id" class="active-indicator"></span>
          </a>
        </div>
      </nav>
      <div class="sidebar-foot"><span class="sidebar-shield"><Icon name="shield" :size="16" /></span><span><b>{{ props.authRequired ? '管理员会话' : '本地控制台' }}</b><small>网关管理权限</small></span></div>
    </aside>
    <div class="shell-body">
      <header class="topbar">
        <div class="crumb"><button class="icon-button menu-button" aria-label="打开导航" aria-controls="navigation" :aria-expanded="drawer" @click="drawer = !drawer"><Icon name="menu" /></button><span class="crumb-root">网关控制台</span><Icon class="crumb-root" name="chevron" :size="13" /><b>{{ active.label }}</b></div>
        <div class="top-actions">
          <button class="icon-button" :aria-label="props.dark ? '切换到浅色主题' : '切换到深色主题'" :title="props.dark ? '浅色主题' : '深色主题'" @click="$emit('theme')"><Icon :name="props.dark ? 'sun' : 'moon'" /></button>
          <template v-if="props.authRequired"><span class="top-divider"></span><button class="logout-button" :disabled="signingOut" aria-label="退出登录" @click="$emit('logout')"><Icon name="logout" :size="17" /><span>{{ signingOut ? '正在退出' : '退出登录' }}</span></button></template>
        </div>
      </header>
      <main class="content">
        <NAlert v-if="error" class="space-bottom" type="error">{{ error }}</NAlert>
        <Suspense><component :is="active.component" :key="active.id" /><template #fallback><div class="panel loading-state" role="status">正在加载页面…</div></template></Suspense>
      </main>
    </div>
  </div>
</template>
