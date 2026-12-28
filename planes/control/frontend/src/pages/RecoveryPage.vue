<template>
  <div class="flex h-full w-full items-center justify-center">
    <div class="flex w-full max-w-sm flex-col gap-4 rounded-lg border bg-background p-8">
      <h1 class="text-center text-2xl font-semibold tracking-tight">{{ title }}</h1>

      <!-- Reading what the link does: a spinner, nothing more. -->
      <div v-if="state === 'checking'" class="flex justify-center py-2" data-testid="recovery-checking">
        <Loader2 class="h-5 w-5 animate-spin text-muted-foreground" />
      </div>

      <!-- A local account: the link sets one new password, then the person signs in with it. -->
      <form
        v-else-if="state === 'set-password'"
        class="flex flex-col gap-4"
        data-testid="recovery-set-password"
        @submit.prevent="setPassword"
      >
        <p class="text-center text-sm text-muted-foreground">
          Choose a new password for <strong class="text-foreground">{{ username }}</strong>.
        </p>
        <!-- The account name, for the browser's password manager. -->
        <input type="text" aria-label="Account name" autocomplete="username" :value="username" class="sr-only" tabindex="-1" aria-hidden="true" readonly />
        <label class="flex flex-col gap-1 text-sm">
          New password
          <Input
            v-model="password"
            required
            minlength="12"
            type="password"
            autocomplete="new-password"
            class="h-10"
            data-testid="recovery-new-password"
          />
          <span class="text-xs text-muted-foreground">At least 12 characters.</span>
        </label>
        <label class="flex flex-col gap-1 text-sm">
          Repeat the new password
          <Input
            v-model="confirmation"
            required
            minlength="12"
            type="password"
            autocomplete="new-password"
            class="h-10"
            data-testid="recovery-confirm-password"
          />
        </label>
        <p v-if="error !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" role="alert" data-testid="recovery-error">{{ error }}</p>
        <Button size="lg" type="submit" :disabled="pending" data-testid="recovery-set-password-submit">
          <Loader2 v-if="pending" class="h-4 w-4 animate-spin" />
          Set new password
        </Button>
      </form>

      <!-- The password is set: sign in with it. -->
      <div v-else-if="state === 'password-set'" class="flex flex-col gap-4 text-center" data-testid="recovery-password-set">
        <p class="text-sm text-muted-foreground">
          The new password for <strong class="text-foreground">{{ username }}</strong> is set. Every
          earlier sign-in of this account is signed out.
        </p>
        <Button size="lg" data-testid="recovery-go-to-sign-in" @click="router.replace('/login')">
          Sign in
        </Button>
      </div>

      <!-- A password cannot help (single sign-on, or password sign-in is off): the link signs in once. -->
      <div v-else-if="state === 'sign-in'" class="flex flex-col gap-4 text-center" data-testid="recovery-sign-in">
        <p class="text-sm text-muted-foreground">
          This link signs in <strong class="text-foreground">{{ username }}</strong> one time.
        </p>
        <p v-if="error !== null" class="select-text whitespace-pre-wrap break-words text-sm text-destructive" role="alert" data-testid="recovery-error">{{ error }}</p>
        <Button size="lg" :disabled="pending" data-testid="recovery-sign-in-submit" @click="signIn">
          <Loader2 v-if="pending" class="h-4 w-4 animate-spin" />
          Sign in as {{ username }}
        </Button>
      </div>

      <!-- The link cannot be used: the control plane's reason. -->
      <p
        v-else
        data-testid="recovery-error"
        role="alert"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-sm text-destructive"
      >{{ error }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * Where a recovery link opens (made on the machine with `onprem-ai-ctl recovery
 * sign-in-link`). The token is in the fragment, so it never reached a server log; it is
 * kept in memory and removed from the address bar at once. The page first asks the
 * control plane what the link does, which spends nothing: for a local account it sets
 * one new password, and the person then signs in with it; where a password cannot help
 * (single sign-on, or password sign-in is off) it signs in once.
 */
import axios from 'axios'
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useAuthStore } from '@/stores/auth'

const NO_TOKEN_MESSAGE =
  'This page needs the whole recovery link, including the part after #token=. ' +
  'Copy the link the recovery command printed, or make a new one on the machine with ' +
  "'onprem-ai-ctl recovery sign-in-link'."

type RecoveryState = 'checking' | 'set-password' | 'password-set' | 'sign-in' | 'refused'

const router = useRouter()
const authStore = useAuthStore()
const state = ref<RecoveryState>('checking')
const username = ref('')
const password = ref('')
const confirmation = ref('')
const pending = ref(false)
const error = ref<string | null>(null)
let token = ''

const title = computed(() =>
  state.value === 'set-password' || state.value === 'password-set' ? 'Set a new password' : 'Recovery sign-in',
)

function reasonOf(reason: unknown): string {
  if (axios.isAxiosError(reason)) {
    const detail = reason.response?.data?.detail
    if (typeof detail === 'string') return detail
    // A validation answer lists its problems; their messages say what to change.
    if (Array.isArray(detail)) return detail.map((item) => item?.msg ?? String(item)).join('\n')
    return reason.message
  }
  return reason instanceof Error ? reason.message : String(reason)
}

onMounted(async () => {
  const fragment = new URLSearchParams(globalThis.location.hash.replace(/^#/, ''))
  token = fragment.get('token') ?? ''
  // The token must not stay in the address bar or the history.
  globalThis.history.replaceState(null, '', globalThis.location.pathname)
  if (token === '') {
    error.value = NO_TOKEN_MESSAGE
    state.value = 'refused'
    return
  }
  try {
    const view = await authStore.checkRecoveryLink(token)
    username.value = view.username
    state.value = view.recovery_action
  } catch (reason) {
    error.value = reasonOf(reason)
    state.value = 'refused'
  }
})

async function setPassword(): Promise<void> {
  error.value = null
  if (password.value !== confirmation.value) {
    error.value = 'The two passwords are not the same. Type the new password again in both fields.'
    return
  }
  pending.value = true
  try {
    await authStore.recoverySetPassword(token, password.value)
    token = ''
    password.value = ''
    confirmation.value = ''
    state.value = 'password-set'
  } catch (reason) {
    error.value = reasonOf(reason)
  } finally {
    pending.value = false
  }
}

async function signIn(): Promise<void> {
  error.value = null
  pending.value = true
  try {
    await authStore.recoverySignIn(token)
    token = ''
    await router.replace('/home')
  } catch (reason) {
    error.value = reasonOf(reason)
  } finally {
    pending.value = false
  }
}
</script>
