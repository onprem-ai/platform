<template>
  <div class="relative flex h-full w-full items-center justify-center">
    <div class="absolute inset-0 flex items-center justify-center pointer-events-none animate-bg-fade" aria-hidden="true">
      <img src="/img/logos/onprem_logo_gray.svg" alt="" class="h-[140vmin] w-[140vmin] object-contain" />
    </div>

    <div class="relative z-10 flex w-full max-w-sm flex-col gap-4 rounded-lg bg-background/90 p-8">
      <div class="text-center">
        <h1 class="text-2xl font-semibold tracking-tight">onprem.ai Control Plane</h1>
        <p class="mt-2 text-muted-foreground" data-testid="login-subtitle">{{ subtitle }}</p>
      </div>

      <!-- A failed single sign-on comes back here with a code; the sentence is the
           control plane's, never text from the URL. -->
      <div
        v-if="singleSignOnError !== null"
        data-testid="single-sign-on-error"
        role="alert"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-sm text-destructive"
      >
        {{ singleSignOnError }}
        <template v-if="errorReportId !== null">
          <br />
          Error report:
          <RouterLink
            data-testid="single-sign-on-error-report"
            class="underline"
            :to="errorReportDetailPath(errorReportId)"
          >{{ errorReportId }}</RouterLink>
        </template>
      </div>

      <!-- Single sign-on only, approved by the human directing the UI (2026-10-01):
           people only ever see the identity provider's sign-in. With no error, the
           browser is on its way there; after an error, the page offers to try again
           and never redirects by itself, so a broken identity provider cannot loop. -->
      <template v-if="singleSignOnOnly">
        <p
          v-if="redirecting"
          data-testid="single-sign-on-redirecting"
          class="flex items-center justify-center gap-2 text-sm text-muted-foreground"
        >
          <Loader2 class="h-4 w-4 animate-spin" />
          Opening the sign-in of {{ singleSignOnDisplayName }}…
        </p>
        <Button
          v-else
          size="lg"
          data-testid="single-sign-on-try-again"
          @click="startSingleSignOn"
        >
          Try again
        </Button>
      </template>

      <template v-else>
        <form class="flex flex-col gap-4" @submit.prevent="login">
          <label class="flex flex-col gap-1 text-sm">
            Username
            <Input v-model="username" required autocomplete="username" class="h-10" />
          </label>
          <label class="flex flex-col gap-1 text-sm">
            Password
            <Input v-model="password" required type="password" autocomplete="current-password" class="h-10" />
          </label>
          <p v-if="error" class="text-sm text-destructive" role="alert">{{ error }}</p>
          <Button size="lg" type="submit" :disabled="loading">
            {{ loading ? 'Signing in…' : 'Sign in' }}
          </Button>
          <button
            type="button"
            class="self-center text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
            data-testid="forgot-password"
            @click="forgotPasswordOpen = true"
          >
            Forgot your password?
          </button>
        </form>

        <!-- Single sign-on, below the password sign-in, drawn only when it is
             switched on (``oidc`` among the login methods) -- a conditional element
             the human directing the UI asked for (2026-10-04). Switched on but not
             usable, it stays drawn, disabled with the control plane's reason. -->
        <template v-if="singleSignOnSwitchedOn">
          <div class="flex items-center gap-2 text-xs text-muted-foreground">
            <span class="h-px flex-1 bg-border" />
            <span data-testid="single-sign-on-heading">or</span>
            <span class="h-px flex-1 bg-border" />
          </div>
          <div class="flex items-center gap-2">
            <Button
              class="flex-1"
              size="lg"
              variant="outline"
              data-testid="single-sign-on-button"
              :disabled="!singleSignOnAvailable"
              @click="startSingleSignOn"
            >
              Sign in with {{ singleSignOnDisplayName }}
            </Button>
            <span
              v-if="!singleSignOnAvailable"
              data-testid="single-sign-on-unavailable"
              class="inline-flex cursor-help text-muted-foreground"
              :title="singleSignOnUnavailableReason"
              :aria-label="singleSignOnUnavailableReason"
            >
              <Info class="h-4 w-4" />
            </span>
          </div>
        </template>
      </template>
    </div>

    <!-- How a person who cannot sign in gets back in: the commands come from the
         control plane, and running them needs a shell on its machine. -->
    <Dialog v-model:open="forgotPasswordOpen">
      <DialogContent class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Forgot your password?</DialogTitle>
          <DialogDescription>
            Passwords are not sent by email. There are two ways back in.
          </DialogDescription>
        </DialogHeader>
        <div class="flex flex-col gap-4 text-sm" data-testid="forgot-password-dialog">
          <div>
            <div class="font-medium">Ask an administrator</div>
            <p class="text-muted-foreground">
              An administrator can set a new password for your account with Set password
              under Configuration → Access → Users.
            </p>
          </div>
          <div class="flex flex-col gap-2">
            <div class="font-medium">No administrator can sign in</div>
            <p class="text-muted-foreground">
              Run this on the control plane machine, in the control plane's install
              directory. It prints a sign-in link that works once, for 15 minutes, with no
              password; then choose Change my password in the account menu.
            </p>
            <template v-if="accountRecovery !== null">
              <div
                v-for="command in recoveryCommands"
                :key="command.testId"
                class="flex flex-col gap-1"
              >
                <span class="text-xs text-muted-foreground">{{ command.label }}</span>
                <div class="flex items-start gap-2 rounded-md border bg-muted/40 p-2">
                  <code
                    class="flex-1 select-text whitespace-pre-wrap break-all font-mono text-xs"
                    :data-testid="command.testId"
                  >{{ command.command }}</code>
                  <CopyButton :value="command.command" :label="command.label.toLowerCase()" />
                </div>
              </div>
            </template>
            <p v-else class="text-xs text-muted-foreground" data-testid="recovery-commands-unavailable">
              The control plane did not answer with the recovery commands. Reload this page.
            </p>
          </div>
        </div>
        <DialogFooter>
          <Button @click="forgotPasswordOpen = false">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
import axios from 'axios'
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Info, Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import CopyButton from '@/components/CopyButton.vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { useAuthStore } from '@/stores/auth'
import { errorReportDetailPath } from '@/utils/errorReports'

/** Where the browser starts single sign-on: a navigation, not an API call, because the
 * control plane answers with a redirect to the identity provider. */
const SINGLE_SIGN_ON_START_PATH = '/api/auth/oidc/login'

const route = useRoute()
const router = useRouter()
const authStore = useAuthStore()
const username = ref('')
const password = ref('')
const loading = ref(false)
const error = ref('')
const redirecting = ref(false)

const singleSignOn = computed(() => authStore.singleSignOn)
const forgotPasswordOpen = ref(false)
const accountRecovery = computed(() => authStore.accountRecovery)
/** The recovery commands the control plane names, each with what it does. */
const recoveryCommands = computed(() => {
  const recovery = accountRecovery.value
  if (recovery === null) return []
  return [
    {
      label: 'Recovery link for your account: set a new password (replace NAME with your username)',
      command: recovery.sign_in_link_command,
      testId: 'recovery-sign-in-link-command',
    },
    {
      label: 'List the accounts and how each signs in',
      command: recovery.status_command,
      testId: 'recovery-status-command',
    },
    {
      label: 'Create a new administrator (replace NAME)',
      command: recovery.create_administrator_command,
      testId: 'recovery-create-administrator-command',
    },
  ]
})
const singleSignOnOnly = computed(
  () => singleSignOn.value !== null && !singleSignOn.value.login_methods.includes('local'),
)
const singleSignOnAvailable = computed(() => singleSignOn.value?.available ?? false)
const singleSignOnDisplayName = computed(() => singleSignOn.value?.display_name ?? 'single sign-on')
const singleSignOnUnavailableReason = computed(
  () =>
    singleSignOn.value?.unavailable_reason ??
    'The control plane did not say whether single sign-on is available. Reload the page.',
)
/** Whether single sign-on is switched on: the control plane lists ``oidc`` among the
 * login methods. Off, the login page shows the password sign-in alone. */
const singleSignOnSwitchedOn = computed(
  () => singleSignOn.value?.login_methods.includes('oidc') ?? false,
)

function queryText(name: string): string | null {
  const value = route.query[name]
  return typeof value === 'string' && value !== '' ? value : null
}

const errorReportId = computed(() => queryText('error_report_id'))
const singleSignOnError = computed(() => {
  const code = queryText('sso_error')
  if (code === null) {
    // Single sign-on only, but it cannot run: say why instead of a blank page.
    if (singleSignOnOnly.value && !singleSignOnAvailable.value) {
      return singleSignOnUnavailableReason.value
    }
    return null
  }
  const message = singleSignOn.value?.error_messages[code]
  // A code this control plane does not know is named as it came, never ignored.
  return message ?? `Single sign-on failed (${code}). Sign in again.`
})
const subtitle = computed(() =>
  singleSignOnOnly.value ? `Sign in with ${singleSignOnDisplayName.value}` : 'Sign in to continue',
)

/** The page to come back to, as the guard passed it; the control plane keeps only a
 * path on its own address. */
const returnPath = computed(() => queryText('redirect'))

function startSingleSignOn() {
  redirecting.value = true
  const target =
    returnPath.value === null
      ? SINGLE_SIGN_ON_START_PATH
      : `${SINGLE_SIGN_ON_START_PATH}?return_to=${encodeURIComponent(returnPath.value)}`
  globalThis.location.assign(target)
}

/** Straight to the identity provider when the control plane says so, unless this
 * page is showing why the last attempt failed. */
function redirectWhenSingleSignOnOnly() {
  if (
    singleSignOn.value?.redirect_to_identity_provider === true &&
    queryText('sso_error') === null &&
    !redirecting.value
  ) {
    startSingleSignOn()
  }
}

onMounted(async () => {
  await authStore.ensureInitialized()
  redirectWhenSingleSignOnOnly()
})
watch(singleSignOn, redirectWhenSingleSignOnOnly)

async function login() {
  loading.value = true
  error.value = ''
  try {
    await authStore.login({ username: username.value, password: password.value })
    const redirect = returnPath.value ?? '/home'
    await router.replace(redirect.startsWith('/') ? redirect : '/home')
  } catch (reason) {
    error.value = axios.isAxiosError(reason)
      ? reason.response?.data?.detail || reason.message
      : reason instanceof Error ? reason.message : String(reason)
  } finally {
    loading.value = false
  }
}
</script>

<style scoped>
.animate-bg-fade { animation: bgFade 1.2s ease-out forwards; opacity: 0; }
@keyframes bgFade { from { opacity: 0; } to { opacity: 0.1; } }
</style>
