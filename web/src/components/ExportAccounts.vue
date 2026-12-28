<script setup lang="ts">
import { computed, inject, ref } from 'vue'
import type { ComputedRef } from 'vue'
import { NAlert, NButton, NCheckbox, NInput } from 'naive-ui'
import ModalPanel from './ModalPanel.vue'
import { admin, download, messageOf } from '../lib/api'

const props = defineProps<{ ids: string[] }>()
const emit = defineEmits<{ close: []; exported: [] }>()
const injectedAuth = inject<ComputedRef<boolean>>('authRequired')
const authRequired = computed(() => injectedAuth?.value ?? true)
const password = ref('')
const confirmed = ref(false)
const busy = ref(false)
const error = ref('')
async function submit() {
  if (busy.value || !confirmed.value || (authRequired.value && !password.value)) return
  busy.value = true; error.value = ''
  const body = authRequired.value ? { ids: props.ids, password: password.value } : { ids: props.ids }
  password.value = ''
  try { await download(`${admin}/accounts/export`, body, `workbuddy-accounts-${new Date().toISOString().slice(0, 10)}.json`); emit('exported') }
  catch (failure) { error.value = messageOf(failure) }
  finally { if ('password' in body) body.password = ''; confirmed.value = false; busy.value = false }
}
</script>

<template>
  <ModalPanel title="确认导出账号" :busy="busy" @close="$emit('close')">
    <form class="form-stack" @submit.prevent="submit">
      <NAlert type="warning" title="导出文件包含敏感凭据">将导出 {{ ids.length }} 个账号的 JSON 凭据。持有者可能获得相应的账号访问权限，请勿共享。</NAlert>
      <NAlert v-if="error" type="error">{{ error }}</NAlert>
      <label v-if="authRequired" class="field">管理员密码<NInput v-model:value="password" type="password" :input-props="{ autocomplete: 'current-password' }" :disabled="busy" placeholder="重新输入密码确认身份" /></label>
      <NCheckbox v-model:checked="confirmed" :disabled="busy">我已了解风险并会妥善保管导出文件。</NCheckbox>
      <div class="modal-actions"><NButton :disabled="busy" @click="$emit('close')">取消</NButton><NButton type="warning" attr-type="submit" :disabled="!confirmed || (authRequired && !password)" :loading="busy">确认并下载</NButton></div>
    </form>
  </ModalPanel>
</template>
