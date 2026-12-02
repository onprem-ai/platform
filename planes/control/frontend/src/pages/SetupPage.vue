<template>
  <div class="flex h-full w-full items-center justify-center">
    <form class="flex w-full max-w-sm flex-col gap-4 rounded-lg border bg-background p-8" @submit.prevent="setup">
      <div class="text-center">
        <h1 class="text-2xl font-semibold tracking-tight">Create administrator</h1>
        <p class="mt-2 text-muted-foreground">Set up the first control-plane account.</p>
      </div>

      <label class="flex flex-col gap-1 text-sm">
        Username
        <Input v-model="username" required autocomplete="username" class="h-10" />
      </label>
      <label class="flex flex-col gap-1 text-sm">
        Password
        <Input v-model="password" required minlength="12" type="password" autocomplete="new-password" class="h-10" />
      </label>
      <label class="flex flex-col gap-1 text-sm">
        Confirm password
        <Input v-model="confirmation" required minlength="12" type="password" autocomplete="new-password" class="h-10" />
      </label>
      <p v-if="error" class="text-sm text-destructive" role="alert">{{ error }}</p>
      <Button size="lg" type="submit" :disabled="loading">
        {{ loading ? 'Creating…' : 'Create administrator' }}
      </Button>
    </form>
  </div>
</template>

<script setup lang="ts">
import axios from 'axios'
import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useAuthStore } from '@/stores/auth'

const router = useRouter()
const authStore = useAuthStore()
const username = ref('admin')
const password = ref('')
const confirmation = ref('')
const loading = ref(false)
const error = ref('')

async function setup() {
  error.value = ''
  if (password.value !== confirmation.value) {
    error.value = 'Passwords do not match'
    return
  }
  loading.value = true
  try {
    await authStore.setup({ username: username.value, password: password.value })
    await router.replace('/home')
  } catch (reason) {
    error.value = axios.isAxiosError(reason)
      ? reason.response?.data?.detail || reason.message
      : reason instanceof Error ? reason.message : String(reason)
  } finally {
    loading.value = false
  }
}
</script>
