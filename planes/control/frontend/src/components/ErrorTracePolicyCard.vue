<!-- src/components/ErrorTracePolicyCard.vue -->
<template>
  <Card data-testid="error-trace-policy-card">
    <CardHeader>
      <div class="flex items-start justify-between gap-4">
        <div class="space-y-1.5">
          <CardTitle class="flex items-center gap-2">
            <Route class="h-5 w-5" />
            Error trace policy
            <button
              type="button"
              class="inline-flex text-muted-foreground hover:text-foreground"
              data-testid="error-trace-policy-explain"
              title="How the error trace policy works"
              aria-label="How the error trace policy works"
              @click="explanationOpen = true"
            >
              <Info class="h-4 w-4" />
            </button>
          </CardTitle>
          <p class="text-sm text-muted-foreground">
            Which traces a failed request leaves: an error report, an audit event, a log
            line, a metric. The first rule that matches decides.
          </p>
        </div>
        <div class="flex items-center gap-1">
          <Button
            variant="outline"
            size="sm"
            data-testid="error-trace-policy-edit"
            :disabled="editUnavailableReason !== null || policy === null"
            @click="openEditor"
          >
            <Loader2 v-if="loading" data-testid="error-trace-policy-edit-loading" class="h-4 w-4 animate-spin" />
            <Pencil v-else class="h-4 w-4" />
            Edit rules
          </Button>
          <Tooltip v-if="editUnavailableReason !== null && !loading">
            <TooltipTrigger as-child>
              <span
                class="inline-flex cursor-help text-muted-foreground"
                data-testid="error-trace-policy-edit-reason"
                :aria-label="editUnavailableReason"
              >
                <Info class="h-4 w-4" />
              </span>
            </TooltipTrigger>
            <TooltipContent class="max-w-xs">{{ editUnavailableReason }}</TooltipContent>
          </Tooltip>
        </div>
      </div>
    </CardHeader>
    <CardContent>
      <Table data-testid="error-trace-policy-table">
        <TableHeader>
          <TableRow>
            <TableHead class="w-16">#</TableHead>
            <TableHead>Caller</TableHead>
            <TableHead>Authentication</TableHead>
            <TableHead>Status</TableHead>
            <TableHead>Path</TableHead>
            <TableHead>Error report</TableHead>
            <TableHead>Audit</TableHead>
            <TableHead>Metric</TableHead>
            <TableHead>Log level</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <TableRow v-if="loading" data-testid="error-trace-policy-loading">
            <TableCell :colspan="COLUMN_COUNT" class="text-center">
              <Loader2 class="inline h-4 w-4 animate-spin text-muted-foreground" />
            </TableCell>
          </TableRow>
          <TableRow v-else-if="loadFailure !== null">
            <TableCell :colspan="COLUMN_COUNT">
              <ApiFailureMessage
                :failure="loadFailure"
                data-testid="error-trace-policy-load-error"
                class="rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
              />
            </TableCell>
          </TableRow>
          <template v-else>
            <template v-for="rule in policy?.rules ?? []" :key="`${rule.source}-${rule.position}`">
              <TableRow :data-testid="`error-trace-rule-${rule.position}`" class="text-xs">
                <TableCell class="whitespace-nowrap">
                  <span class="flex items-center gap-2">
                    {{ rule.position }}
                    <Badge
                      v-if="rule.source === 'shipped_default'"
                      variant="secondary"
                      :data-testid="`error-trace-rule-${rule.position}-default`"
                      title="Shipped with the control plane; it cannot be changed, only refined by a rule above it"
                    >Default</Badge>
                  </span>
                </TableCell>
                <TableCell>{{ callerLabel(rule.caller) }}</TableCell>
                <TableCell>{{ authenticationLabel(rule.authentication) }}</TableCell>
                <TableCell><code class="font-mono">{{ rule.status }}</code></TableCell>
                <TableCell><code class="break-all font-mono">{{ rule.path }}</code></TableCell>
                <TableCell>{{ onOff(rule.error_report) }}</TableCell>
                <TableCell>{{ onOff(rule.audit) }}</TableCell>
                <TableCell>{{ onOff(rule.metric) }}</TableCell>
                <TableCell>{{ logLevelLabel(rule.log_level) }}</TableCell>
              </TableRow>
              <!-- A rule without warnings has no warning row: a container whose subject
                   is absent. Every column above is drawn whatever the rule says. -->
              <TableRow
                v-if="rule.warnings.length > 0"
                :data-testid="`error-trace-rule-${rule.position}-warnings`"
                class="hover:bg-transparent"
              >
                <TableCell :colspan="COLUMN_COUNT" class="pt-0">
                  <p
                    v-for="(warning, warningIndex) in rule.warnings"
                    :key="warningIndex"
                    :data-testid="`error-trace-rule-${rule.position}-warning`"
                    class="flex items-start gap-1.5 text-xs text-amber-600"
                  >
                    <TriangleAlert class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" />
                    <span>{{ warning }}</span>
                  </p>
                </TableCell>
              </TableRow>
            </template>
          </template>
        </TableBody>
      </Table>
    </CardContent>
  </Card>

  <Dialog v-model:open="explanationOpen">
    <DialogContent class="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Error trace policy</DialogTitle>
        <DialogDescription>
          What a failed request leaves behind, decided rule by rule.
        </DialogDescription>
      </DialogHeader>
      <div class="space-y-2 text-sm" data-testid="error-trace-policy-explanation">
        <p>
          Every failed request is checked against the rules from the top. The first rule
          whose caller, authentication, status and path all match decides which traces
          the failure leaves: an error report support can read, an audit event, a log
          line at the chosen level, and a metric.
        </p>
        <p>
          Your own rules come first; the defaults shipped with the control plane follow
          and cannot be changed, only refined by a rule above them. A status is a code
          (404), a list (401,403), a class (4xx) or * for any; in a path, * matches any
          characters.
        </p>
        <p>
          A rule that gives up a trace carries a warning naming what is lost. Without an
          error report, a customer who meets the failure has nothing to send to support.
        </p>
      </div>
    </DialogContent>
  </Dialog>

  <Dialog v-model:open="editorOpen">
    <DialogContent class="sm:max-w-6xl">
      <div class="grid gap-4" data-testid="error-trace-policy-editor">
        <DialogHeader>
          <DialogTitle>Edit error trace rules</DialogTitle>
          <DialogDescription>
            Your rules are checked first, top to bottom; the defaults below them follow and
            cannot be changed. The first rule that matches decides.
          </DialogDescription>
        </DialogHeader>

        <ApiFailureMessage
          v-if="saveFailure !== null"
          :failure="saveFailure"
          data-testid="error-trace-policy-save-error"
          class="rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
        <ul
          v-if="unplacedProblems.length > 0"
          data-testid="error-trace-policy-problems"
          class="space-y-1 rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        >
          <li v-for="(problem, problemIndex) in unplacedProblems" :key="problemIndex">{{ problem }}</li>
        </ul>

        <Table>
          <TableHeader>
            <TableRow>
              <TableHead class="w-16">#</TableHead>
              <TableHead>Caller</TableHead>
              <TableHead>Authentication</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Path</TableHead>
              <TableHead>Error report</TableHead>
              <TableHead>Audit</TableHead>
              <TableHead>Metric</TableHead>
              <TableHead>Log level</TableHead>
              <TableHead class="text-right">Order</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow v-if="draft.length === 0" data-testid="error-trace-draft-empty">
              <TableCell :colspan="COLUMN_COUNT + 1" class="text-center text-xs text-muted-foreground">
                No rules of your own: the defaults below decide. Add rule writes one above them.
              </TableCell>
            </TableRow>
            <template v-for="(row, index) in draft" :key="row.key">
              <TableRow :data-testid="`error-trace-draft-${index}`" class="text-xs">
                <TableCell>{{ index + 1 }}</TableCell>
                <TableCell>
                  <Select v-model="row.rule.caller">
                    <SelectTrigger class="h-8 min-w-[8rem] text-xs" :data-testid="`error-trace-draft-${index}-caller`" aria-label="Caller">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem v-for="option in CALLERS" :key="option" :value="option">
                        {{ callerLabel(option) }}
                      </SelectItem>
                    </SelectContent>
                  </Select>
                </TableCell>
                <TableCell>
                  <Select v-model="row.rule.authentication">
                    <SelectTrigger class="h-8 min-w-[9rem] text-xs" :data-testid="`error-trace-draft-${index}-authentication`" aria-label="Authentication">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem v-for="option in AUTHENTICATIONS" :key="option" :value="option">
                        {{ authenticationLabel(option) }}
                      </SelectItem>
                    </SelectContent>
                  </Select>
                </TableCell>
                <TableCell>
                  <Input
                    v-model="row.rule.status"
                    class="h-8 w-24 font-mono text-xs"
                    :data-testid="`error-trace-draft-${index}-status`"
                    aria-label="Status"
                  />
                </TableCell>
                <TableCell>
                  <Input
                    v-model="row.rule.path"
                    class="h-8 min-w-[12rem] font-mono text-xs"
                    :data-testid="`error-trace-draft-${index}-path`"
                    aria-label="Path"
                  />
                </TableCell>
                <TableCell>
                  <Switch
                    v-model="row.rule.error_report"
                    :data-testid="`error-trace-draft-${index}-error-report`"
                    aria-label="Error report"
                  />
                </TableCell>
                <TableCell>
                  <Switch
                    v-model="row.rule.audit"
                    :data-testid="`error-trace-draft-${index}-audit`"
                    aria-label="Audit"
                  />
                </TableCell>
                <TableCell>
                  <Switch
                    v-model="row.rule.metric"
                    :data-testid="`error-trace-draft-${index}-metric`"
                    aria-label="Metric"
                  />
                </TableCell>
                <TableCell>
                  <Select v-model="row.rule.log_level">
                    <SelectTrigger class="h-8 min-w-[6rem] text-xs" :data-testid="`error-trace-draft-${index}-log-level`" aria-label="Log level">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem v-for="option in LOG_LEVELS" :key="option" :value="option">
                        {{ logLevelLabel(option) }}
                      </SelectItem>
                    </SelectContent>
                  </Select>
                </TableCell>
                <TableCell class="whitespace-nowrap text-right">
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    class="size-7"
                    :data-testid="`error-trace-draft-${index}-up`"
                    :disabled="index === 0"
                    :title="index === 0 ? 'Already the first rule' : 'Move up'"
                    aria-label="Move up"
                    @click="move(index, -1)"
                  >
                    <ArrowUp class="h-4 w-4" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    class="size-7"
                    :data-testid="`error-trace-draft-${index}-down`"
                    :disabled="index === draft.length - 1"
                    :title="index === draft.length - 1 ? 'Already the last of your rules; the defaults always follow' : 'Move down'"
                    aria-label="Move down"
                    @click="move(index, 1)"
                  >
                    <ArrowDown class="h-4 w-4" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    class="size-7 text-destructive"
                    :data-testid="`error-trace-draft-${index}-remove`"
                    title="Remove this rule"
                    aria-label="Remove this rule"
                    @click="remove(index)"
                  >
                    <Trash2 class="h-4 w-4" />
                  </Button>
                </TableCell>
              </TableRow>
              <!-- The control plane's problems with this rule, beside it. -->
              <TableRow
                v-if="row.problems.length > 0"
                :data-testid="`error-trace-draft-${index}-problems`"
                class="hover:bg-transparent"
              >
                <TableCell :colspan="COLUMN_COUNT + 1" class="pt-0">
                  <p
                    v-for="(problem, problemIndex) in row.problems"
                    :key="problemIndex"
                    class="flex items-start gap-1.5 text-xs text-destructive"
                  >
                    <TriangleAlert class="mt-0.5 h-3.5 w-3.5 flex-shrink-0" />
                    <span>{{ problem }}</span>
                  </p>
                </TableCell>
              </TableRow>
            </template>
            <TableRow
              v-for="(rule, index) in shippedDefaults"
              :key="`default-${rule.position}`"
              :data-testid="`error-trace-draft-default-${index}`"
              class="text-xs text-muted-foreground"
            >
              <TableCell class="whitespace-nowrap">
                <span class="flex items-center gap-2">
                  {{ draft.length + index + 1 }}
                  <Badge variant="secondary">Default</Badge>
                </span>
              </TableCell>
              <TableCell>{{ callerLabel(rule.caller) }}</TableCell>
              <TableCell>{{ authenticationLabel(rule.authentication) }}</TableCell>
              <TableCell><code class="font-mono">{{ rule.status }}</code></TableCell>
              <TableCell><code class="break-all font-mono">{{ rule.path }}</code></TableCell>
              <TableCell>{{ onOff(rule.error_report) }}</TableCell>
              <TableCell>{{ onOff(rule.audit) }}</TableCell>
              <TableCell>{{ onOff(rule.metric) }}</TableCell>
              <TableCell>{{ logLevelLabel(rule.log_level) }}</TableCell>
              <TableCell class="text-right" title="Shipped with the control plane; it cannot be changed">
                read-only
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>

        <DialogFooter class="flex items-center justify-between gap-2 sm:justify-between">
          <Button variant="outline" data-testid="error-trace-policy-add" @click="addRule">
            <Plus class="h-4 w-4" />
            Add rule
          </Button>
          <div class="flex gap-2">
            <Button variant="outline" :disabled="saving" @click="editorOpen = false">Cancel</Button>
            <Button data-testid="error-trace-policy-save" :disabled="saving" @click="save">
              <Loader2 v-if="saving" class="h-4 w-4 animate-spin" />
              Save
            </Button>
          </div>
        </DialogFooter>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Error trace policy" card: every rule the control plane
 * applies to a failed request, in order, with the warnings it computed for each, and
 * the editor for the administrator's own rules.
 *
 * Everything shown is the control plane's answer: the order, which rules are shipped
 * defaults, the warnings. The editor submits what the administrator typed and renders
 * the control plane's refusal beside the rule it names; it validates nothing and
 * computes no warning itself. The values a new rule starts
 * with are form defaults the administrator sees and can change before saving.
 */
import { computed, onMounted, ref } from 'vue'
import { toast } from 'vue-sonner'
import {
  ArrowDown,
  ArrowUp,
  Info,
  Loader2,
  Pencil,
  Plus,
  Route,
  Trash2,
  TriangleAlert,
} from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useAuthStore } from '@/stores/auth'
import { apiFailureOf, errorReportIdOf, type ApiFailure } from '@/utils/error'
import {
  getErrorTracePolicy,
  updateErrorTracePolicy,
  type ErrorTraceAuthentication,
  type ErrorTraceCaller,
  type ErrorTraceLogLevel,
  type ErrorTracePolicyView,
  type ErrorTraceRule,
} from '@/utils/errorTracePolicyCommands'

const COLUMN_COUNT = 9

const CALLERS: ErrorTraceCaller[] = ['*', 'ui', 'api', 'mcp']
const AUTHENTICATIONS: ErrorTraceAuthentication[] = ['*', 'authenticated', 'unauthenticated', 'rejected']
const LOG_LEVELS: ErrorTraceLogLevel[] = ['off', 'info', 'warning', 'error']

const CALLER_LABELS: Record<string, string> = {
  '*': 'Any',
  ui: 'Control plane pages',
  api: 'API',
  mcp: 'MCP',
}
const AUTHENTICATION_LABELS: Record<string, string> = {
  '*': 'Any',
  authenticated: 'Signed in',
  unauthenticated: 'Not signed in',
  rejected: 'Credentials rejected',
}
const LOG_LEVEL_LABELS: Record<string, string> = {
  off: 'Off',
  info: 'Info',
  warning: 'Warning',
  error: 'Error',
}

/** A value this frontend does not know yet is shown as the control plane spelled it. */
const callerLabel = (value: string): string => CALLER_LABELS[value] ?? value
const authenticationLabel = (value: string): string => AUTHENTICATION_LABELS[value] ?? value
const logLevelLabel = (value: string): string => LOG_LEVEL_LABELS[value] ?? value
const onOff = (value: boolean): string => (value ? 'on' : 'off')

const NOT_ADMINISTRATOR_REASON =
  'Changing the error trace policy needs the permission settings:write (the Administrator role). Ask an administrator to edit the rules.'
const READ_FAILED_REASON =
  'The current rules could not be read, so they cannot be edited. Reload the page to read them again.'

/** What a new rule starts with in the editor: values the administrator sees and can
 * change before saving, never stored on their own. */
const NEW_RULE: ErrorTraceRule = {
  caller: '*',
  authentication: 'authenticated',
  status: '4xx',
  path: '*',
  error_report: true,
  audit: true,
  metric: true,
  log_level: 'warning',
}

const auth = useAuthStore()

const loading = ref(true)
const policy = ref<ErrorTracePolicyView | null>(null)
const loadFailure = ref<ApiFailure | null>(null)
const explanationOpen = ref(false)

const editUnavailableReason = computed<string | null>(() => {
  if (loading.value) return null
  if (loadFailure.value !== null) return READ_FAILED_REASON
  if (!auth.can('settings:write')) return NOT_ADMINISTRATOR_REASON
  return null
})

onMounted(async () => {
  try {
    policy.value = await getErrorTracePolicy()
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(error, 'The control plane did not return the error trace policy')
  } finally {
    loading.value = false
  }
})

// The editor.

interface DraftRow {
  key: number
  rule: ErrorTraceRule
  /** The control plane's problems with this rule from the last refused save. */
  problems: string[]
}

let nextDraftKey = 0
const editorOpen = ref(false)
const saving = ref(false)
const draft = ref<DraftRow[]>([])
const saveFailure = ref<ApiFailure | null>(null)
const unplacedProblems = ref<string[]>([])

const shippedDefaults = computed(
  () => policy.value?.rules.filter((rule) => rule.source === 'shipped_default') ?? [],
)

function draftRow(rule: ErrorTraceRule): DraftRow {
  nextDraftKey += 1
  return { key: nextDraftKey, rule: { ...rule }, problems: [] }
}

function clearProblems(): void {
  saveFailure.value = null
  unplacedProblems.value = []
  for (const row of draft.value) row.problems = []
}

function openEditor(): void {
  if (policy.value === null) return
  draft.value = policy.value.rules
    .filter((rule) => rule.source === 'stored')
    .map((rule) =>
      draftRow({
        caller: rule.caller,
        authentication: rule.authentication,
        status: rule.status,
        path: rule.path,
        error_report: rule.error_report,
        audit: rule.audit,
        metric: rule.metric,
        log_level: rule.log_level,
      }),
    )
  clearProblems()
  editorOpen.value = true
}

function addRule(): void {
  draft.value.push(draftRow(NEW_RULE))
}

function remove(index: number): void {
  draft.value.splice(index, 1)
}

function move(index: number, offset: -1 | 1): void {
  const target = index + offset
  if (target < 0 || target >= draft.value.length) return
  const rows = [...draft.value]
  ;[rows[index], rows[target]] = [rows[target], rows[index]]
  draft.value = rows
}

const FIELD_LABELS: Record<string, string> = {
  caller: 'Caller',
  authentication: 'Authentication',
  status: 'Status',
  path: 'Path',
  error_report: 'Error report',
  audit: 'Audit',
  metric: 'Metric',
  log_level: 'Log level',
}

interface ValidationProblem {
  loc?: unknown[]
  msg?: unknown
}

/** The 422's problem list, or null when the refusal is not one. */
function validationProblemsOf(error: unknown): ValidationProblem[] | null {
  const response = (error as { response?: { status?: number; data?: { detail?: unknown } } } | null)
    ?.response
  if (response?.status !== 422 || !Array.isArray(response.data?.detail)) return null
  return response.data.detail as ValidationProblem[]
}

/** Puts each problem beside the rule its location names (`["body", "rules", index,
 * field]`); a problem that names no rule goes above the table. */
function placeProblems(problems: ValidationProblem[], sentRows: DraftRow[]): void {
  for (const problem of problems) {
    const message = typeof problem.msg === 'string' ? problem.msg : JSON.stringify(problem)
    const loc = Array.isArray(problem.loc) ? problem.loc : []
    const index = loc[0] === 'body' && loc[1] === 'rules' ? loc[2] : undefined
    const row = typeof index === 'number' ? sentRows[index] : undefined
    if (row === undefined) {
      unplacedProblems.value.push(message)
      continue
    }
    const field = typeof loc[3] === 'string' ? FIELD_LABELS[loc[3]] ?? loc[3] : null
    row.problems.push(field === null ? message : `${field}: ${message}`)
  }
}

async function save(): Promise<void> {
  clearProblems()
  saving.value = true
  const sentRows = [...draft.value]
  try {
    policy.value = await updateErrorTracePolicy(sentRows.map((row) => ({ ...row.rule })))
    editorOpen.value = false
    toast.success('Error trace policy saved.')
  } catch (error: unknown) {
    const problems = validationProblemsOf(error)
    if (problems === null) {
      saveFailure.value = apiFailureOf(error, 'The control plane did not accept the rules')
      return
    }
    saveFailure.value = {
      message: 'The control plane did not accept the rules. Each problem is shown beside its rule.',
      errorReportId: errorReportIdOf(error),
    }
    placeProblems(problems, sentRows)
  } finally {
    saving.value = false
  }
}
</script>
