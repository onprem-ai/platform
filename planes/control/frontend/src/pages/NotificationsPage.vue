<template>
  <div class="space-y-6" data-testid="notifications-page">
    <header class="flex flex-wrap items-center gap-3">
      <RouterLink :to="{ name: RouteNames.Alerts }">
        <Button variant="ghost" size="sm">
          <ArrowLeft class="h-4 w-4 mr-1" />
          Alerts
        </Button>
      </RouterLink>
      <BellRing class="h-5 w-5" />
      <h1 class="text-2xl font-semibold">Notifications</h1>
      <InfoHint :text="NOTIFICATIONS_INFO" data-testid="notifications-info" />

      <!-- The applied state: whether the notification service runs what is stored. -->
      <span class="flex items-center gap-1.5 text-sm" data-testid="notifications-applied">
        <Loader2 v-if="config === null && configError === null" class="h-4 w-4 animate-spin text-muted-foreground" />
        <template v-else-if="config !== null">
          <Badge v-if="config.applied" variant="outline" data-testid="notifications-applied-badge">Applied</Badge>
          <template v-else>
            <Badge variant="outline" class="border-amber-500/50 text-amber-700 dark:text-amber-400" data-testid="notifications-applied-badge">Not applied</Badge>
            <InfoHint
              tone="alert"
              title="Not applied"
              :text="config.not_applied_reason ?? ''"
              data-testid="notifications-not-applied-reason"
            />
            <RouterLink
              v-if="config.error_report_id !== null"
              class="text-xs underline underline-offset-2"
              :to="errorReportDetailPath(config.error_report_id)"
              data-testid="notifications-error-report"
            >Error report {{ config.error_report_id }}</RouterLink>
          </template>
        </template>
      </span>

      <div class="ml-auto flex flex-wrap items-center gap-2">
        <span class="inline-flex items-center gap-1">
          <Button
            variant="outline"
            size="sm"
            data-testid="notifications-send-test"
            :disabled="testDisabledReason !== null"
            @click="openTestDialog"
          >
            <Loader2 v-if="config === null && configError === null" class="h-4 w-4 animate-spin" />
            <Send v-else class="h-4 w-4" />
            Send test notification
          </Button>
          <InfoHint v-if="testDisabledReason !== null" :text="testDisabledReason" data-testid="notifications-send-test-why" />
        </span>
        <span class="inline-flex items-center gap-1">
          <Button
            variant="outline"
            size="sm"
            data-testid="notifications-edit-templates"
            :disabled="!auth.can('settings:write')"
            @click="openTemplatesDialog"
          >
            <FileText class="h-4 w-4" />
            Edit templates
          </Button>
          <InfoHint v-if="!auth.can('settings:write')" :text="SETTINGS_WRITE_NEEDED" data-testid="notifications-edit-templates-why" />
        </span>
        <span class="inline-flex items-center gap-1">
          <Button
            variant="outline"
            size="sm"
            data-testid="notifications-edit-secrets"
            :disabled="secretsDisabledReason !== null"
            @click="openSecretsDialog"
          >
            <KeyRound class="h-4 w-4" />
            Edit secrets
          </Button>
          <InfoHint v-if="secretsDisabledReason !== null" :text="secretsDisabledReason" data-testid="notifications-edit-secrets-why" />
        </span>
      </div>
    </header>

    <ApiFailureMessage
      v-if="configError !== null"
      :failure="configError"
      data-testid="notifications-load-error"
      class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />

    <Card>
      <CardContent class="space-y-3 pt-6">
        <div class="flex flex-wrap items-center gap-2 text-sm">
          <span class="font-medium">Alertmanager configuration</span>
          <Badge v-if="config !== null && config.alertmanager_config === null" variant="outline" data-testid="notifications-default-badge">
            Shipped default: sends nothing
          </Badge>
          <a
            class="ml-auto text-xs underline underline-offset-2"
            :href="ALERTMANAGER_CONFIGURATION_REFERENCE"
            target="_blank"
            rel="noopener noreferrer"
          >Configuration reference (Alertmanager 0.28)</a>
        </div>
        <p class="text-xs text-muted-foreground" data-testid="notifications-secrets-note">
          <Loader2 v-if="config === null && configError === null" class="inline h-3 w-3 animate-spin" />
          <template v-else-if="config !== null">{{ config.secrets_note }}</template>
        </p>
        <div v-if="config === null && configError === null" class="flex h-64 items-center justify-center rounded-md border">
          <Loader2 class="h-5 w-5 animate-spin text-muted-foreground" />
        </div>
        <CodeEditor
          v-else-if="config !== null"
          v-model="editedConfig"
          language="yaml"
          :readonly="!auth.can('settings:write')"
          class="min-h-[24rem]"
          data-testid="notifications-config-editor"
        />
        <div class="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground" data-testid="notifications-references">
          <span>References:
            <template v-if="config === null"><Loader2 v-if="configError === null" class="inline h-3 w-3 animate-spin" /></template>
            <template v-else-if="config.referenced_variable_names.length === 0">none</template>
            <code v-else>{{ asReferences(config.referenced_variable_names) }}</code>
          </span>
          <span>Secrets defined:
            <template v-if="config === null"><Loader2 v-if="configError === null" class="inline h-3 w-3 animate-spin" /></template>
            <template v-else-if="config.defined_variable_names.length === 0">none</template>
            <code v-else>{{ config.defined_variable_names.join(', ') }}</code>
          </span>
        </div>
        <ApiFailureMessage
          v-if="saveError !== null"
          :failure="saveError"
          data-testid="notifications-save-error"
          class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
        />
        <p v-if="validated" class="text-sm text-emerald-700 dark:text-emerald-400" data-testid="notifications-validated">
          The notification service would load this configuration.
        </p>
        <div class="flex flex-wrap items-center justify-end gap-2">
          <span class="inline-flex items-center gap-1">
            <Button
              variant="outline"
              size="sm"
              data-testid="notifications-reset-default"
              :disabled="resetDisabledReason !== null || !canSave"
              @click="resetToDefault"
            >Return to the default</Button>
            <InfoHint v-if="resetDisabledReason !== null" :text="resetDisabledReason" data-testid="notifications-reset-default-why" />
          </span>
          <Button variant="outline" size="sm" data-testid="notifications-validate" :disabled="!canSave" @click="save(true)">
            <Loader2 v-if="saving === 'validate'" class="h-4 w-4 animate-spin" />
            Validate
          </Button>
          <span class="inline-flex items-center gap-1">
            <Button size="sm" data-testid="notifications-save" :disabled="!canSave" @click="save(false)">
              <Loader2 v-if="saving === 'save'" class="h-4 w-4 animate-spin" />
              Save
            </Button>
            <InfoHint v-if="!auth.can('settings:write')" :text="SETTINGS_WRITE_NEEDED" data-testid="notifications-save-why" />
          </span>
        </div>
      </CardContent>
    </Card>

    <!-- Templates: the text of each notification, {{ define }} blocks. -->
    <Dialog v-model:open="templatesOpen">
      <DialogContent class="sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Notification templates</DialogTitle>
          <DialogDescription>
            Define the text of a notification with <code v-pre>{{ define "name" }}…{{ end }}</code>
            and use it in the configuration with <code v-pre>{{ template "name" . }}</code>.
            Templates hold no secrets: they are message text.
            <a class="underline underline-offset-2" :href="ALERTMANAGER_TEMPLATE_REFERENCE" target="_blank" rel="noopener noreferrer">Template reference</a>
          </DialogDescription>
        </DialogHeader>
        <div v-if="templates === null && templatesError === null" class="flex h-48 items-center justify-center rounded-md border">
          <Loader2 class="h-5 w-5 animate-spin text-muted-foreground" />
        </div>
        <CodeEditor v-else-if="templates !== null" v-model="editedTemplates" language="text" class="min-h-[18rem]" data-testid="notifications-templates-editor" />
        <p v-if="templates !== null" class="text-xs text-muted-foreground" data-testid="notifications-template-names">
          Defined: <template v-if="templates.defined_template_names.length === 0">none</template>
          <code v-else>{{ templates.defined_template_names.join(', ') }}</code>
        </p>
        <ApiFailureMessage
          v-if="templatesError !== null"
          :failure="templatesError"
          data-testid="notifications-templates-error"
          class="text-sm text-destructive"
        />
        <DialogFooter>
          <Button variant="outline" @click="templatesOpen = false">Cancel</Button>
          <Button variant="outline" data-testid="notifications-templates-validate" :disabled="templates === null || templatesSaving" @click="saveTemplates(true)">Validate</Button>
          <Button data-testid="notifications-templates-save" :disabled="templates === null || templatesSaving" @click="saveTemplates(false)">
            <Loader2 v-if="templatesSaving" class="h-4 w-4 animate-spin" />
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Secrets: shown only in this dialog and dropped when it closes. -->
    <Dialog :open="secretsOpen" @update:open="(open: boolean) => { if (!open) closeSecretsDialog() }">
      <DialogContent class="sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Notification secrets</DialogTitle>
          <DialogDescription>
            One <code>NAME=value</code> per line. The configuration refers to each as
            <code v-pre>${NAME}</code>. Opening this dialog is recorded in the audit log;
            the values are stored encrypted.
          </DialogDescription>
        </DialogHeader>
        <div v-if="secrets === null && secretsError === null" class="flex h-48 items-center justify-center rounded-md border">
          <Loader2 class="h-5 w-5 animate-spin text-muted-foreground" />
        </div>
        <CodeEditor v-else-if="secrets !== null" v-model="editedSecrets" language="dotenv" class="min-h-[14rem]" data-testid="notifications-secrets-editor" />
        <p v-if="config !== null" class="text-xs text-muted-foreground" data-testid="notifications-secrets-references">
          The configuration refers to:
          <template v-if="config.referenced_variable_names.length === 0">none</template>
          <code v-else>{{ config.referenced_variable_names.join(', ') }}</code>
        </p>
        <ApiFailureMessage
          v-if="secretsError !== null"
          :failure="secretsError"
          data-testid="notifications-secrets-error"
          class="text-sm text-destructive"
        />
        <DialogFooter>
          <Button variant="outline" @click="closeSecretsDialog">Cancel</Button>
          <Button data-testid="notifications-secrets-save" :disabled="secrets === null || secretsSaving" @click="saveSecrets">
            <Loader2 v-if="secretsSaving" class="h-4 w-4 animate-spin" />
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Test notification: where it goes first (a dry run), then send. -->
    <Dialog v-model:open="testOpen">
      <DialogContent class="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Send a test notification</DialogTitle>
          <DialogDescription>
            One test alert through the running routing. Its labels decide where it goes.
            It resolves after five minutes, and destinations that send resolved messages
            send a second one then. It does not show on the Alerts page.
          </DialogDescription>
        </DialogHeader>
        <label class="flex flex-col gap-1 text-sm">
          Labels, one <code>name=value</code> per line
          <Textarea v-model="testLabelsText" class="min-h-[6rem] font-mono text-xs" data-testid="notifications-test-labels" @update:model-value="routedReceivers = null" />
        </label>
        <div class="text-sm" data-testid="notifications-test-receivers">
          Goes to:
          <Loader2 v-if="routing" class="inline h-4 w-4 animate-spin" />
          <template v-else-if="routedReceivers === null">
            <Button variant="link" size="sm" class="h-auto p-0" data-testid="notifications-test-route" @click="routeTest">show</Button>
          </template>
          <template v-else-if="routedReceivers.length === 0">no receiver</template>
          <code v-else>{{ routedReceivers.join(', ') }}</code>
        </div>
        <ApiFailureMessage
          v-if="testError !== null"
          :failure="testError"
          data-testid="notifications-test-error"
          class="text-sm text-destructive"
        />
        <DialogFooter>
          <Button variant="outline" @click="testOpen = false">Cancel</Button>
          <Button data-testid="notifications-test-send" :disabled="testSending" @click="sendTest">
            <Loader2 v-if="testSending" class="h-4 w-4 animate-spin" />
            Send
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * Notifications: where alert notifications go, as Alertmanager's own configuration.
 *
 * The page edits what the control plane stores and renders what it answers: the
 * configuration (readable by every account with settings:read), the templates, and
 * the secrets the configuration refers to as ${NAME} (shown and replaced only with
 * alert-notification-secrets:reveal, every reveal in the audit log). The control plane
 * checks each change with Alertmanager's own tool and says whether Alertmanager runs
 * it; nothing here checks or derives a fact. docs/architecture/metrics-and-observability.md.
 */
import { computed, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { toast } from 'vue-sonner'
import { ArrowLeft, BellRing, FileText, KeyRound, Loader2, Send } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CodeEditor from '@/components/CodeEditor.vue'
import InfoHint from '@/components/InfoHint.vue'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Textarea } from '@/components/ui/textarea'
import { RouteNames } from '@/router/route-names'
import { useAuthStore } from '@/stores/auth'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'
import {
  getAlertNotificationsConfig,
  getAlertNotificationsTemplates,
  revealAlertNotificationsSecrets,
  sendTestNotification,
  updateAlertNotificationsConfig,
  updateAlertNotificationsSecrets,
  updateAlertNotificationsTemplates,
  type AlertNotificationsConfigView,
  type AlertNotificationsTemplatesView,
  type RevealedAlertNotificationsSecrets,
} from '@/utils/alertNotificationCommands'

const NOTIFICATIONS_INFO =
  'When an alert fires, the notification service sends it where this configuration routes '
  + 'it: a Microsoft Teams channel, email, a webhook and others. Write it in Alertmanager\'s '
  + 'own format; the control plane checks each change before it is used.'
const SETTINGS_WRITE_NEEDED = 'Changing notifications needs the permission settings:write (the Administrator role).'
const ALERTMANAGER_CONFIGURATION_REFERENCE =
  'https://prometheus.io/docs/alerting/0.28/configuration/'
const ALERTMANAGER_TEMPLATE_REFERENCE =
  'https://prometheus.io/docs/alerting/0.28/notifications/'

const auth = useAuthStore()

const config = ref<AlertNotificationsConfigView | null>(null)
const configError = ref<ApiFailure | null>(null)
const editedConfig = ref('')
const saving = ref<'save' | 'validate' | null>(null)
const saveError = ref<ApiFailure | null>(null)
const validated = ref(false)

const templatesOpen = ref(false)
const templates = ref<AlertNotificationsTemplatesView | null>(null)
const templatesError = ref<ApiFailure | null>(null)
const editedTemplates = ref('')
const templatesSaving = ref(false)

const secretsOpen = ref(false)
const secrets = ref<RevealedAlertNotificationsSecrets | null>(null)
const secretsError = ref<ApiFailure | null>(null)
const editedSecrets = ref('')
const secretsSaving = ref(false)

const testOpen = ref(false)
const testLabelsText = ref('alertname=NotificationTest\nseverity=warning')
const routedReceivers = ref<string[] | null>(null)
const routing = ref(false)
const testSending = ref(false)
const testError = ref<ApiFailure | null>(null)

const canSave = computed(
  () => config.value !== null && auth.can('settings:write') && saving.value === null,
)

const resetDisabledReason = computed((): string | null => {
  if (!auth.can('settings:write')) return SETTINGS_WRITE_NEEDED
  if (config.value !== null && config.value.alertmanager_config === null) {
    return 'The shipped default is already in effect.'
  }
  return null
})

const secretsDisabledReason = computed((): string | null => {
  if (!auth.can('alert-notification-secrets:reveal')) {
    return 'Showing and changing the secrets needs the permission alert-notification-secrets:reveal (the Administrator role).'
  }
  if (!auth.can('settings:write')) return SETTINGS_WRITE_NEEDED
  return null
})

const testDisabledReason = computed((): string | null => {
  if (!auth.can('settings:write')) return 'Sending a test notification needs the permission settings:write (the Administrator role).'
  if (config.value === null) return configError.value === null ? null : 'The configuration could not be read.'
  if (!config.value.notification_configured) {
    return 'The configuration sends nothing yet: add a receiver (for example a Teams channel) and save it first.'
  }
  return null
})

/** The names as the configuration writes them: `${NAME}`. */
function asReferences(names: string[]): string {
  return names.map((name) => '$' + '{' + name + '}').join(', ')
}

onMounted(loadConfig)

async function loadConfig(): Promise<void> {
  try {
    const answer = await getAlertNotificationsConfig()
    config.value = answer
    editedConfig.value = answer.alertmanager_config ?? answer.default_alertmanager_config
    configError.value = null
  } catch (error) {
    configError.value = apiFailureOf(error, 'The notification configuration could not be read')
  }
}

async function save(dryRun: boolean): Promise<void> {
  const current = config.value
  if (current === null) return
  saving.value = dryRun ? 'validate' : 'save'
  saveError.value = null
  validated.value = false
  try {
    const answer = await updateAlertNotificationsConfig(
      editedConfig.value,
      current.alertmanager_config_sha256,
      dryRun,
    )
    if (dryRun) {
      validated.value = true
    } else {
      config.value = answer
      toast.success('Notification configuration saved')
    }
  } catch (error) {
    saveError.value = apiFailureOf(error, 'The configuration could not be saved')
  } finally {
    saving.value = null
  }
}

async function resetToDefault(): Promise<void> {
  const current = config.value
  if (current === null) return
  if (!window.confirm('Return to the shipped default? It sends no notification.')) return
  saving.value = 'save'
  saveError.value = null
  try {
    const answer = await updateAlertNotificationsConfig(null, current.alertmanager_config_sha256, false)
    config.value = answer
    editedConfig.value = answer.default_alertmanager_config
    toast.success('Returned to the default: no notification is sent')
  } catch (error) {
    saveError.value = apiFailureOf(error, 'The configuration could not be reset')
  } finally {
    saving.value = null
  }
}

async function openTemplatesDialog(): Promise<void> {
  templatesOpen.value = true
  templates.value = null
  templatesError.value = null
  try {
    const answer = await getAlertNotificationsTemplates()
    templates.value = answer
    editedTemplates.value = answer.alertmanager_templates ?? ''
  } catch (error) {
    templatesError.value = apiFailureOf(error, 'The templates could not be read')
  }
}

async function saveTemplates(dryRun: boolean): Promise<void> {
  const current = templates.value
  if (current === null) return
  templatesSaving.value = true
  templatesError.value = null
  try {
    const text = editedTemplates.value.trim() === '' ? null : editedTemplates.value
    const answer = await updateAlertNotificationsTemplates(text, current.alertmanager_templates_sha256, dryRun)
    if (dryRun) {
      toast.success('The notification service would load these templates')
    } else {
      templates.value = answer
      templatesOpen.value = false
      toast.success('Templates saved')
      await loadConfig()
    }
  } catch (error) {
    templatesError.value = apiFailureOf(error, 'The templates could not be saved')
  } finally {
    templatesSaving.value = false
  }
}

async function openSecretsDialog(): Promise<void> {
  secretsOpen.value = true
  secrets.value = null
  secretsError.value = null
  try {
    const answer = await revealAlertNotificationsSecrets()
    secrets.value = answer
    editedSecrets.value = answer.alertmanager_dotenv
  } catch (error) {
    secretsError.value = apiFailureOf(error, 'The secrets could not be shown')
  }
}

function closeSecretsDialog(): void {
  secretsOpen.value = false
  secrets.value = null
  editedSecrets.value = ''
}

async function saveSecrets(): Promise<void> {
  const current = secrets.value
  if (current === null) return
  secretsSaving.value = true
  secretsError.value = null
  try {
    await updateAlertNotificationsSecrets(editedSecrets.value, current.alertmanager_dotenv_sha256, false)
    closeSecretsDialog()
    toast.success('Secrets saved')
    await loadConfig()
  } catch (error) {
    secretsError.value = apiFailureOf(error, 'The secrets could not be saved')
  } finally {
    secretsSaving.value = false
  }
}

function openTestDialog(): void {
  testOpen.value = true
  routedReceivers.value = null
  testError.value = null
}

/** The labels as typed, `name=value` per line; the control plane checks the names. */
function typedLabels(): Record<string, string> | null {
  const labels: Record<string, string> = {}
  for (const line of testLabelsText.value.split('\n')) {
    if (line.trim() === '') continue
    const separator = line.indexOf('=')
    if (separator === -1) {
      testError.value = localFailure(`"${line.trim()}" has no "=": write each label as name=value.`)
      return null
    }
    labels[line.slice(0, separator).trim()] = line.slice(separator + 1).trim()
  }
  return labels
}

async function routeTest(): Promise<void> {
  testError.value = null
  const labels = typedLabels()
  if (labels === null) return
  routing.value = true
  try {
    routedReceivers.value = (await sendTestNotification(labels, true)).routed_receiver_names
  } catch (error) {
    testError.value = apiFailureOf(error, 'The routing could not be tested')
  } finally {
    routing.value = false
  }
}

async function sendTest(): Promise<void> {
  testError.value = null
  const labels = typedLabels()
  if (labels === null) return
  testSending.value = true
  try {
    const sent = await sendTestNotification(labels, false)
    testOpen.value = false
    toast.success(
      sent.routed_receiver_names.length === 0
        ? 'Test notification sent; the routing sends it to no receiver'
        : `Test notification sent to ${sent.routed_receiver_names.join(', ')}`,
    )
  } catch (error) {
    testError.value = apiFailureOf(error, 'The test notification could not be sent')
  } finally {
    testSending.value = false
  }
}
</script>
