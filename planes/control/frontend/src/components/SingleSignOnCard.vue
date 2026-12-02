<!-- src/components/SingleSignOnCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <LogIn class="h-5 w-5" />
        Sign-in
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        How people sign in, and how long they stay signed in. Single sign-on lets them use
        the accounts your identity provider manages (Keycloak, Microsoft Entra ID,
        Authentik, Okta, or any OpenID Connect provider).
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="loading" class="flex items-center gap-2 text-sm text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" /> Loading...
      </div>
      <template v-else>
        <ApiFailureMessage
          v-if="loadError !== null"
          :failure="loadError"
          data-testid="single-sign-on-load-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />

        <!-- The two environment-only switches, always drawn with their state. -->
        <div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
          <span class="text-muted-foreground">Plain HTTP allowed:</span>
          <span
            data-testid="single-sign-on-insecure-http"
            :class="view?.allow_insecure_http ? 'text-amber-600' : ''"
            :title="view?.allow_insecure_http
              ? 'OIDC_ALLOW_INSECURE_HTTP is set: anyone on the network can read sign-in codes and session cookies. For development and testing only.'
              : 'Single sign-on runs over HTTPS only. OIDC_ALLOW_INSECURE_HTTP in the deployment changes this, for development and testing.'"
          >{{ view === null ? 'N/A' : view.allow_insecure_http ? 'yes (development only)' : 'no' }}</span>
          <span class="text-muted-foreground">Passwords forced on:</span>
          <span
            data-testid="single-sign-on-force-local-login"
            :class="view?.force_local_login ? 'text-amber-600' : ''"
            :title="view?.force_local_login
              ? 'AUTH_FORCE_LOCAL_LOGIN is set: every local account can sign in with its password, whatever the login methods say. Remove it once the way back in is no longer needed.'
              : 'The login methods decide whether anyone may sign in with a password. AUTH_FORCE_LOCAL_LOGIN in the deployment is the recovery override.'"
          >{{ view === null ? 'N/A' : view.force_local_login ? 'yes (recovery override)' : 'no' }}</span>
        </div>

        <div class="space-y-1">
          <Label for="session-max-age-hours" class="flex items-center gap-1">
            Stay signed in for
            <SourceInfo
              data-testid="session-max-age-source"
              :text="view?.session_max_age_source === 'deployment'
                ? 'Set by the deployment (SESSION_MAX_AGE). Change it in the deployment configuration and restart the control plane.'
                : 'Stored in the control plane, changed here.'"
            />
          </Label>
          <div class="flex items-center gap-2">
            <Input
              id="session-max-age-hours"
              v-model="sessionMaxAgeHours"
              type="number"
              step="any"
              data-testid="session-max-age-hours"
              :placeholder="sessionMaxAgePlaceholder"
              :disabled="!loaded || view?.session_max_age_source === 'deployment'"
            />
            <span class="text-sm text-muted-foreground">hours</span>
          </div>
          <p class="text-xs text-muted-foreground">
            From the sign-in, whatever happens in between. Shortening it signs out every
            session older than the new length. Empty means the default, shown in the field.
          </p>
        </div>

        <fieldset class="space-y-2" data-testid="single-sign-on-login-methods">
          <legend class="flex items-center gap-1 text-sm font-medium">
            Login methods
            <SourceInfo
              data-testid="single-sign-on-login-methods-source"
              :text="view?.login_methods_source === 'deployment'
                ? 'Set by the deployment (LOGIN_METHODS). Change it in the deployment configuration and restart the control plane.'
                : 'Stored in the control plane, changed here.'"
            />
          </legend>
          <!-- Each box is always drawn; one that cannot change now is disabled with the
               control plane's reason beside it. -->
          <label
            v-for="choice in view?.login_method_choices ?? []"
            :key="choice.login_method"
            class="flex items-start gap-2 text-sm"
          >
            <input
              type="checkbox"
              class="mt-1"
              :data-testid="`single-sign-on-login-method-${choice.login_method}`"
              :checked="loginMethods.includes(choice.login_method)"
              :disabled="!loaded || choice.unavailable_reason !== null"
              @change="toggleLoginMethod(choice.login_method, ($event.target as HTMLInputElement).checked)"
            />
            <span class="flex flex-col">
              <span>{{ LOGIN_METHOD_LABELS[choice.login_method] }}</span>
              <span
                v-if="choice.unavailable_reason !== null"
                :data-testid="`single-sign-on-login-method-${choice.login_method}-reason`"
                class="flex items-start gap-1 text-xs text-muted-foreground"
              >
                <Info class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" />
                {{ choice.unavailable_reason }}
              </span>
            </span>
          </label>
          <p class="text-xs text-muted-foreground" data-testid="single-sign-on-login-methods-effect">
            {{ loginMethodsEffect }}
          </p>
        </fieldset>

        <div class="space-y-1 text-xs">
          <span class="text-muted-foreground">Redirect URI to register at the identity provider:</span>
          <span class="flex items-center gap-2">
            <code data-testid="single-sign-on-redirect-uri" class="select-text break-all font-mono">{{ view?.redirect_uri ?? 'N/A' }}</code>
            <CopyButton
              :value="view?.redirect_uri ?? ''"
              label="the redirect URI"
              :disabled="!view?.redirect_uri"
              disabled-reason="The control plane could not tell the address this page reached it on"
            />
          </span>
        </div>

        <p
          data-testid="single-sign-on-identity-provider-source"
          class="flex items-start gap-1 text-xs text-muted-foreground"
        >
          <Info class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" />
          <template v-if="identityProviderManaged">
            Set by the deployment ({{ view?.identity_provider_environment_variable }} and the
            other OIDC_* variables). Change them in the deployment configuration and restart
            the control plane.
          </template>
          <template v-else>Stored in the control plane, changed here.</template>
        </p>

        <div v-for="field in TEXT_FIELDS" :key="field.key" class="space-y-1">
          <Label :for="`single-sign-on-${field.key}`">{{ field.label }}</Label>
          <Input
            :id="`single-sign-on-${field.key}`"
            v-model="form[field.key]"
            :data-testid="`single-sign-on-${field.key}`"
            :placeholder="placeholderOf(field.key)"
            :disabled="!loaded || identityProviderManaged"
          />
          <p v-if="field.hint" class="text-xs text-muted-foreground">{{ field.hint }}</p>
        </div>

        <div class="space-y-1">
          <Label for="single-sign-on-client-secret" class="flex items-center justify-between">
            Client secret
            <span
              data-testid="single-sign-on-client-secret-state"
              class="text-xs font-normal text-muted-foreground"
            >{{ view?.oidc_client_secret_configured ? 'stored' : 'not set' }}</span>
          </Label>
          <Input
            id="single-sign-on-client-secret"
            v-model="clientSecret"
            type="password"
            autocomplete="off"
            data-testid="single-sign-on-client-secret"
            :placeholder="view?.oidc_client_secret_configured ? 'Leave empty to keep the stored secret' : ''"
            :disabled="!loaded || identityProviderManaged"
          />
        </div>

        <ApiFailureMessage
          v-if="errorMessage !== null"
          :failure="errorMessage"
          data-testid="single-sign-on-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />

        <div
          v-if="connectionTest !== null"
          data-testid="single-sign-on-connection-test"
          class="rounded border p-2 text-xs"
          :class="connectionTest.succeeded ? 'border-primary/40' : 'border-destructive/40 text-destructive'"
        >
          <p class="font-medium">
            {{ connectionTest.succeeded ? 'The connection test passed.' : 'The connection test failed.' }}
          </p>
          <ul class="ml-4 list-disc">
            <li v-for="check in connectionTest.checks" :key="check">{{ check }}</li>
          </ul>
          <p v-if="connectionTest.next_step" class="mt-1">{{ connectionTest.next_step }}</p>
        </div>

        <div class="flex flex-wrap items-center justify-end gap-2">
          <Button
            variant="outline"
            data-testid="single-sign-on-test-connection"
            :disabled="!loaded || testing"
            @click="testConnection"
          >
            <Loader2 v-if="testing" class="h-4 w-4 mr-2 animate-spin" />
            Test connection
          </Button>
          <Button
            data-testid="save-single-sign-on"
            :disabled="!loaded || saving"
            @click="save"
          >
            <Loader2 v-if="saving" class="h-4 w-4 mr-2 animate-spin" />
            Save single sign-on settings
          </Button>
        </div>
      </template>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Single sign-on" card.
 *
 * Everything it shows is the control plane's answer: the values in effect and where
 * they came from, the redirect URI, which login modes can be chosen and why not, and
 * the counts the switch-off confirmation names. Saving sends the fields the operator
 * changed; the control plane runs the connection test when single sign-on is switched
 * on, and refuses a switch-off until it is confirmed.
 */
import { computed, defineComponent, h, onMounted, reactive, ref } from 'vue'
import { toast } from 'vue-sonner'
import { Info, Loader2, LogIn } from 'lucide-vue-next'
import CopyButton from '@/components/CopyButton.vue'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import {
  apiFailureOf,
  errorReportIdOf,
  localFailure,
  showFailureToast,
  type ApiFailure,
} from '@/utils/error'
import {
  getSingleSignOnSettings,
  testSingleSignOnConnection,
  updateSingleSignOnSettings,
  type ConnectionTestResult,
  type LoginMethod,
  type SingleSignOnConnectionTestRequest,
  type SingleSignOnSettingsUpdate,
  type SingleSignOnSettingsView,
} from '@/utils/singleSignOnCommands'

/** An info icon whose hover text says where a value comes from. */
const SourceInfo = defineComponent({
  props: { text: { type: String, required: true } },
  setup(props) {
    return () =>
      h('span', { class: 'inline-flex cursor-help text-muted-foreground', title: props.text, 'aria-label': props.text }, [
        h(Info, { class: 'h-3.5 w-3.5' }),
      ])
  },
})

const LOGIN_METHOD_LABELS: Record<LoginMethod, string> = {
  local: 'Password',
  oidc: 'Single sign-on',
}

type TextFieldKey =
  | 'oidc_issuer_url'
  | 'oidc_client_id'
  | 'oidc_display_name'
  | 'oidc_administrator_group'
  | 'oidc_operator_group'
  | 'oidc_viewer_group'
  | 'oidc_allowed_group'
  | 'oidc_groups_claim'
  | 'oidc_username_claim'
  | 'oidc_account_url'

const TEXT_FIELDS: { key: TextFieldKey; label: string; hint?: string }[] = [
  {
    key: 'oidc_issuer_url',
    label: 'Issuer URL',
    hint: 'The address your identity provider names as its issuer, for example https://keycloak.example.com/realms/company.',
  },
  { key: 'oidc_client_id', label: 'Client ID' },
  { key: 'oidc_display_name', label: 'Name on the sign-in button' },
  {
    key: 'oidc_administrator_group',
    label: 'Administrator group',
    hint: 'Members hold the Administrator role here, checked at every sign-in. For Entra ID, enter the group object ID.',
  },
  {
    key: 'oidc_operator_group',
    label: 'Operator group',
    hint: 'Members hold the Operator role: they deploy, scale and restart models.',
  },
  {
    key: 'oidc_viewer_group',
    label: 'Viewer group',
    hint: 'Members hold the Viewer role: they read everything and change nothing. With no role group set, everyone signing in is an operator; with any set, someone in none of them is a viewer.',
  },
  {
    key: 'oidc_allowed_group',
    label: 'Allowed group',
    hint: 'Only members may sign in. Empty: everyone the identity provider signs in may.',
  },
  { key: 'oidc_groups_claim', label: 'Groups claim' },
  { key: 'oidc_username_claim', label: 'Username claim' },
  {
    key: 'oidc_account_url',
    label: 'Account management URL',
    hint: 'Where people manage their own account at the identity provider, for example https://keycloak.example.com/realms/company/account. People signed in with single sign-on find it as Account in their user menu. Empty: no Account item.',
  },
]

const loading = ref(true)
const loaded = ref(false)
const saving = ref(false)
const testing = ref(false)
const loadError = ref<ApiFailure | null>(null)
const errorMessage = ref<ApiFailure | null>(null)
const view = ref<SingleSignOnSettingsView | null>(null)
const connectionTest = ref<ConnectionTestResult | null>(null)
const loginMethods = ref<LoginMethod[]>([])
/** Hours as the operator types them; the control plane stores and checks seconds. */
const sessionMaxAgeHours = ref<string | number>('')
const sessionMaxAgePlaceholder = computed(() =>
  view.value === null ? '' : String(view.value.default_session_max_age_seconds / 3600),
)
const clientSecret = ref('')
const form = reactive<Record<TextFieldKey, string>>({
  oidc_issuer_url: '',
  oidc_client_id: '',
  oidc_display_name: '',
  oidc_administrator_group: '',
  oidc_operator_group: '',
  oidc_viewer_group: '',
  oidc_allowed_group: '',
  oidc_groups_claim: '',
  oidc_username_claim: '',
  oidc_account_url: '',
})

const identityProviderManaged = computed(() => view.value?.identity_provider_source === 'deployment')

/** What the boxes mean together, in one sentence. */
const loginMethodsEffect = computed(() => {
  const local = loginMethods.value.includes('local')
  const oidc = loginMethods.value.includes('oidc')
  if (local && oidc) return 'People sign in with a password or with single sign-on.'
  if (oidc) {
    return (
      'People sign in with single sign-on only: browsers go straight to the identity ' +
      'provider, and nobody sees this control plane\'s own sign-in page. Members of ' +
      'the administrator group are administrators. The way back in, when nobody can ' +
      'sign in, is the recovery command on the machine.'
    )
  }
  return 'People sign in with a password only.'
})

/** The boxes in the control plane's order: local first. Which combinations are
 * allowed is the control plane's answer when the settings are saved. */
function toggleLoginMethod(method: LoginMethod, checked: boolean) {
  const chosen = new Set(loginMethods.value)
  if (checked) chosen.add(method)
  else chosen.delete(method)
  loginMethods.value = (['local', 'oidc'] as LoginMethod[]).filter((each) => chosen.has(each))
}

function placeholderOf(key: TextFieldKey): string {
  if (key === 'oidc_display_name') return view.value?.default_display_name ?? ''
  if (key === 'oidc_groups_claim') return view.value?.default_groups_claim ?? ''
  if (key === 'oidc_username_claim') return view.value?.default_username_claim ?? ''
  return ''
}

function apply(settings: SingleSignOnSettingsView): void {
  view.value = settings
  loginMethods.value = [...settings.configured_login_methods]
  // The deployment's value, or what is stored here; empty when the default applies.
  sessionMaxAgeHours.value =
    settings.session_max_age_source === 'deployment'
      ? String(settings.session_max_age_seconds / 3600)
      : settings.stored_session_max_age_seconds === null
        ? ''
        : String(settings.stored_session_max_age_seconds / 3600)
  for (const field of TEXT_FIELDS) form[field.key] = settings[field.key] ?? ''
  clientSecret.value = ''
}

async function load(): Promise<void> {
  try {
    apply(await getSingleSignOnSettings())
    loaded.value = true
    loadError.value = null
  } catch (error: unknown) {
    loadError.value = apiFailureOf(error, 'The control plane did not return the single sign-on settings')
  } finally {
    loading.value = false
  }
}

onMounted(load)

const NOT_A_NUMBER_OF_HOURS_MESSAGE =
  'Stay signed in for must be a number of hours, or empty for the default.'

/** The typed session length in seconds; null for empty (the default), `undefined`
 * when the field holds no number. Whether it is in range is the control plane's
 * answer. */
function sessionMaxAgeSeconds(): number | null | undefined {
  const typed = String(sessionMaxAgeHours.value).trim()
  if (typed === '') return null
  const hours = Number(typed)
  return Number.isFinite(hours) ? Math.round(hours * 3600) : undefined
}

/** Only what the operator changed: an untouched field keeps the stored value, and an
 * emptied one is cleared. Null when a field holds something that cannot be sent. */
function changes(): SingleSignOnSettingsUpdate | null {
  const update: SingleSignOnSettingsUpdate = {}
  const current = view.value
  if (current === null) return update
  if (loginMethods.value.join(',') !== current.configured_login_methods.join(',')) {
    update.login_methods = [...loginMethods.value]
  }
  if (current.session_max_age_source === 'stored') {
    const seconds = sessionMaxAgeSeconds()
    if (seconds === undefined) return null
    if (seconds !== current.stored_session_max_age_seconds) update.session_max_age_seconds = seconds
  }
  if (current.identity_provider_source === 'stored') {
    for (const field of TEXT_FIELDS) {
      const typed = form[field.key].trim()
      if (typed !== (current[field.key] ?? '')) update[field.key] = typed === '' ? null : typed
    }
    if (clientSecret.value.trim() !== '') update.oidc_client_secret = clientSecret.value.trim()
  }
  return update
}

function switchOffConfirmation(settings: SingleSignOnSettingsView): string {
  const accounts = settings.single_sign_on_account_count
  const keys = settings.single_sign_on_control_plane_api_key_count
  return (
    `Switch single sign-on off? ${accounts} single sign-on account${accounts === 1 ? '' : 's'} ` +
    `and their ${keys} control plane API key${keys === 1 ? '' : 's'} stop working until ` +
    'single sign-on is switched on again.'
  )
}

async function save(): Promise<void> {
  const current = view.value
  if (!loaded.value || current === null) return
  errorMessage.value = null
  const update = changes()
  if (update === null) {
    errorMessage.value = localFailure(NOT_A_NUMBER_OF_HOURS_MESSAGE)
    return
  }
  if (Object.keys(update).length === 0) {
    toast.success('Nothing changed.')
    return
  }
  if (
    update.login_methods !== undefined &&
    !update.login_methods.includes('oidc') &&
    current.configured_login_methods.includes('oidc')
  ) {
    if (!globalThis.confirm(switchOffConfirmation(current))) return
    update.confirm_single_sign_on_accounts_stop = true
  }
  saving.value = true
  try {
    apply(await updateSingleSignOnSettings(update))
    toast.success('Single sign-on settings saved.')
  } catch (error: unknown) {
    errorMessage.value = {
      message: showFailureToast('The single sign-on settings were not saved', error),
      errorReportId: errorReportIdOf(error),
    }
  } finally {
    saving.value = false
  }
}

/** The identity provider fields the operator changed and has not saved: the
 * connection test tests them instead of the stored ones. */
const CONNECTION_TEST_FIELDS = [
  'oidc_issuer_url',
  'oidc_client_id',
  'oidc_groups_claim',
  'oidc_allowed_group',
  'oidc_administrator_group',
  'oidc_operator_group',
  'oidc_viewer_group',
] as const satisfies readonly TextFieldKey[]

function typedForConnectionTest(): SingleSignOnConnectionTestRequest {
  const update = changes() ?? {}
  const typed: SingleSignOnConnectionTestRequest = {}
  for (const key of CONNECTION_TEST_FIELDS) {
    if (key in update) typed[key] = update[key]
  }
  return typed
}

async function testConnection(): Promise<void> {
  testing.value = true
  errorMessage.value = null
  try {
    connectionTest.value = await testSingleSignOnConnection(typedForConnectionTest())
  } catch (error: unknown) {
    errorMessage.value = {
      message: showFailureToast('The connection test could not run', error),
      errorReportId: errorReportIdOf(error),
    }
  } finally {
    testing.value = false
  }
}
</script>
