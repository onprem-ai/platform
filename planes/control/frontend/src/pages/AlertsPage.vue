<template>
  <div>
    <!-- Page header -->
    <div class="flex justify-between items-center mb-6">
      <div class="flex items-center gap-2">
        <Bell class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="text-2xl font-semibold">Alerts</h1>
        <!-- Zero buckets are hidden (Grafana-style): "166 OK" alone already
             says nothing is wrong; permanent "0 Critical, 0 Warnings" is noise. -->
        <span class="text-sm text-muted-foreground">
          - <button
              type="button"
              class="font-medium text-muted-foreground hover:underline focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
              data-testid="alerts-count-ok"
              title="Show every alert rule, whatever its state"
              @click="alertListFilter = 'all'"
            >{{ alertStateCounts.ok }} OK</button><template v-if="alertStateCounts.critical > 0">, <button
              type="button"
              :class="['font-medium hover:underline focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring', SEVERITY_TEXT_CLASS.critical]"
              data-testid="alerts-count-critical"
              title="Show only the active critical alerts"
              @click="alertListFilter = 'critical'"
            >{{ alertStateCounts.critical }} Critical</button></template><template v-if="alertStateCounts.warning > 0">, <button
              type="button"
              :class="['font-medium hover:underline focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring', SEVERITY_TEXT_CLASS.warning]"
              data-testid="alerts-count-warning"
              title="Show only the active warning alerts"
              @click="alertListFilter = 'warning'"
            >{{ alertStateCounts.warning }} Warning{{ alertStateCounts.warning === 1 ? '' : 's' }}</button></template><template v-if="alertStateCounts.other > 0">, <button
              type="button"
              :class="['font-medium hover:underline focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring', SEVERITY_TEXT_CLASS.other]"
              data-testid="alerts-count-other"
              title="Show only the active alerts with another severity, or none declared"
              @click="alertListFilter = 'other'"
            >{{ alertStateCounts.other }} Other</button></template>, <button
              type="button"
              class="font-medium text-muted-foreground hover:underline focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
              data-testid="alerts-count-held"
              title="Show only the acknowledged and silenced alerts"
              @click="alertListFilter = 'held'"
            >{{ alertStateCounts.held }} Acknowledged or silenced</button>
        </span>
      </div>
      <div class="flex items-center gap-2">
        <Select v-model="alertListFilter">
          <SelectTrigger class="h-8 w-auto min-w-[6.5rem] text-xs" data-testid="alerts-state-filter" aria-label="State">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All states</SelectItem>
            <SelectItem value="critical">Critical</SelectItem>
            <SelectItem value="warning">Warning</SelectItem>
            <SelectItem value="other">Other</SelectItem>
            <SelectItem value="held">Acknowledged or silenced</SelectItem>
          </SelectContent>
        </Select>
        <!-- Node filter, always drawn (DEVELOPMENT.md, UI): it lists every
             inference node from the node inventory, not only the nodes that
             have an alert right now. Counts are per-node ACTIVE error
             instances (firing or pending, expected excluded): red critical,
             amber warning, green when clean. With no node to choose, it is
             disabled and its info icon says why. -->
        <Select v-model="nodeFilter" :disabled="nodeOptions.length === 0">
          <SelectTrigger class="h-8 w-auto min-w-[8rem] text-xs" data-testid="alerts-node-filter" aria-label="Inference node">
            <SelectValue placeholder="All nodes" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">All nodes</SelectItem>
            <SelectItem v-for="node in nodeOptions" :key="node.key" :value="node.key">
              <span class="flex items-center gap-1.5">
                <span>{{ node.name }}</span>
                <span v-if="node.critical > 0" class="font-medium" :class="SEVERITY_TEXT_CLASS.critical">
                  {{ node.critical }}
                </span>
                <span v-if="node.warning > 0" class="font-medium" :class="SEVERITY_TEXT_CLASS.warning">
                  {{ node.warning }}
                </span>
                <span
                  v-if="node.critical === 0 && node.warning === 0"
                  class="text-green-600 dark:text-green-500"
                >
                  ok
                </span>
              </span>
            </SelectItem>
          </SelectContent>
        </Select>
        <Tooltip v-if="nodeOptions.length === 0">
          <TooltipTrigger as-child>
            <span
              class="inline-flex cursor-help text-muted-foreground"
              :aria-label="nodeFilterUnavailableReason"
              data-testid="alerts-node-filter-unavailable"
            >
              <Info class="h-4 w-4" />
            </span>
          </TooltipTrigger>
          <TooltipContent class="max-w-xs">{{ nodeFilterUnavailableReason }}</TooltipContent>
        </Tooltip>
        <Button
          variant="outline"
          size="sm"
          @click="$router.push({ name: RouteNames.Notifications })"
        >
          <BellRing class="h-4 w-4 mr-2" />
          Notifications
        </Button>
      </div>
    </div>

    <div v-if="loading && groups.length === 0" class="text-center py-8 text-muted-foreground">
      <RefreshCw class="h-8 w-8 mx-auto mb-2 animate-spin" />
      Loading alert rules...
    </div>

    <div v-else-if="error" class="flex items-start gap-3 p-4 rounded-lg border border-destructive/50 bg-destructive/10">
      <AlertCircle class="h-6 w-6 text-destructive flex-shrink-0" />
      <div>
        <div class="font-medium text-destructive">Failed to load alerts</div>
        <div class="text-sm text-muted-foreground">{{ error }}</div>
      </div>
    </div>

    <template v-else>
      <div
        v-if="silenceStateError"
        class="mb-4 flex items-start gap-2 rounded-lg border border-amber-500/50 bg-amber-500/10 p-3 text-sm"
        data-testid="alerts-silence-state-error"
      >
        <AlertCircle class="h-4 w-4 mt-0.5 shrink-0 text-amber-500" />
        <div>
          <div class="font-medium">Acknowledged and silenced alerts are not shown as such</div>
          <div class="text-muted-foreground">
            Cause: {{ silenceStateError }}. Every active alert is shown as open until the
            alerting services answer again; check them on the Status page.
          </div>
        </div>
      </div>
      <div v-if="groups.length === 0" class="text-center py-8 text-muted-foreground">
        No alert rules found. The alert service may be unreachable, or no alert rules are configured.
      </div>

      <div v-else-if="categorizedGroups.length === 0" class="text-center py-8 text-muted-foreground">
        No active {{ alertListFilterLabel }} alerts. Expected alerts (e.g. the Watchdog heartbeat) are hidden by this filter.
      </div>

      <!-- Two-column layout: content, and its index on the right (order-last), as on
           the Documentation page. -->
      <div v-else class="flex gap-8">
        <!-- The index -->
        <nav class="hidden lg:block w-52 shrink-0 order-last">
          <div class="sticky top-8">
            <div class="text-xs font-semibold uppercase tracking-wider text-muted-foreground mb-3">
              On this page
            </div>
            <ul class="space-y-0.5">
              <template v-for="category in categorizedGroups" :key="category.label">
                <li>
                  <a
                    :href="`#cat-${slugify(category.label)}`"
                    class="toc-link toc-category"
                    :class="{ 'toc-active': activeSectionId === `cat-${slugify(category.label)}` }"
                    @click.prevent="scrollToSection(`cat-${slugify(category.label)}`)"
                  >
                    {{ category.label }}
                  </a>
                </li>
                <li v-for="group in category.groups" :key="group.name">
                  <a
                    :href="`#grp-${slugify(group.name)}`"
                    class="toc-link toc-group"
                    :class="{ 'toc-active': activeSectionId === `grp-${slugify(group.name)}` }"
                    @click.prevent="scrollToSection(`grp-${slugify(group.name)}`)"
                  >
                    <span class="flex items-center gap-1.5">
                      {{ group.name }}
                      <span class="text-[10px] text-muted-foreground/70">{{ group.rules.length }}</span>
                      <template v-for="severity in SEVERITY_BUCKETS" :key="severity">
                        <span
                          v-if="groupActiveErrorCounts(group)[severity] > 0"
                          class="inline-flex items-center justify-center w-4 h-4 text-[9px] font-bold rounded-full"
                          :class="SEVERITY_COUNT_DOT_CLASS[severity]"
                          :title="`${groupActiveErrorCounts(group)[severity]} active ${severity}`"
                        >
                          {{ groupActiveErrorCounts(group)[severity] }}
                        </span>
                      </template>
                    </span>
                  </a>
                </li>
              </template>
            </ul>
          </div>
        </nav>

        <!-- Main content -->
        <div class="flex-1 min-w-0 space-y-6">
          <div v-for="category in categorizedGroups" :key="category.label" class="space-y-4">
            <div :id="`cat-${slugify(category.label)}`" class="toc-section flex items-center gap-2 scroll-mt-6">
              <h2 class="text-lg font-semibold">{{ category.label }}</h2>
              <template v-for="severity in SEVERITY_BUCKETS" :key="severity">
                <Badge
                  v-if="categoryActiveErrorCounts(category)[severity] > 0"
                  :variant="SEVERITY_BADGE_VARIANT[severity]"
                  class="text-[10px]"
                  :data-testid="`alerts-category-count-${severity}`"
                >
                  {{ categoryActiveErrorCounts(category)[severity] }} {{ severity }}
                </Badge>
              </template>
            </div>

            <div v-for="group in category.groups" :key="group.name" :id="`grp-${slugify(group.name)}`" class="toc-section scroll-mt-6">
            <!-- The group's name as a heading and its rules as cards of their own, on the
                 page itself: no card around the group. -->
            <h3 class="mb-2 font-mono text-base font-semibold">{{ group.name }}</h3>
            <div class="space-y-3">
              <div
                v-for="rule in group.rules"
                :key="rule.name"
                class="surface flex items-start gap-3 p-3"
              >
                <div class="mt-0.5">
                  <div
                    class="w-2.5 h-2.5 rounded-full"
                    :class="stateIndicatorClass(rule)"
                  />
                </div>
                <div class="flex-1 min-w-0">
                  <div class="flex items-center gap-2 flex-wrap">
                    <span class="font-medium text-sm">{{ rule.name }}</span>
                    <Badge
                      :variant="stateBadgeVariant(rule)"
                      class="text-[10px]"
                      :class="{ 'opacity-70': rule.state === 'pending' && !rule.is_expected }"
                    >
                      {{ stateBadgeText(rule) }}
                    </Badge>
                    <Badge
                      variant="outline"
                      class="text-[10px]"
                      :title="rule.severity === null ? 'This rule declares no severity label; it counts as an error' : undefined"
                    >
                      {{ rule.severity ?? NO_SEVERITY }}
                    </Badge>
                    <span v-if="rule.for_seconds > 0" class="text-[10px] text-muted-foreground">
                      for {{ formatDuration(rule.for_seconds) }}
                    </span>
                  </div>
                  <div v-if="rule.description" class="text-sm text-muted-foreground mt-1">
                    {{ rule.description }}
                  </div>
                  <div v-if="rule.active_alerts.length > 0" class="mt-2 space-y-1.5">
                    <!-- One block per alert INSTANCE: a rule fires once per unique
                         label set, so the labels are what tell instances apart -->
                    <div
                      v-for="(alert, idx) in rule.active_alerts"
                      :key="idx"
                      class="text-xs rounded px-2 py-1.5 space-y-1"
                      :class="instanceBoxClass(alert, rule)"
                    >
                      <div>
                        <span
                          v-if="alert.labels['inference_node']"
                          class="font-medium"
                        >{{ alert.labels['inference_node'] }} ·</span>
                        {{ alert.state === 'pending' ? 'Pending' : 'Firing' }} since
                        {{ formatTimestamp(alert.active_at) }}
                        <span v-if="alert.value !== null">; value: {{ alert.value }}</span>
                      </div>
                      <div v-if="instanceLabels(alert).length > 0" class="flex flex-wrap gap-1">
                        <span
                          v-for="[labelName, labelValue] in instanceLabels(alert)"
                          :key="labelName"
                          class="font-mono text-[10px] text-foreground bg-background/60 border border-border/60 rounded px-1 py-0.5"
                        >
                          {{ labelName }}={{ labelValue }}
                        </span>
                      </div>
                      <div
                        v-if="renderedInstanceDescription(rule, alert)"
                        class="text-muted-foreground whitespace-pre-line"
                      >
                        {{ renderedInstanceDescription(rule, alert) }}
                      </div>
                      <div
                        v-for="[annotationName, annotationValue] in extraInstanceAnnotations(alert)"
                        :key="annotationName"
                        class="text-muted-foreground break-all"
                      >
                        <span class="font-medium">{{ annotationName }}:</span>
                        <a
                          v-if="isHttpUrl(annotationValue)"
                          :href="annotationValue"
                          target="_blank"
                          rel="noopener noreferrer"
                          class="underline"
                        >
                          {{ annotationValue }}
                        </a>
                        <span v-else> {{ annotationValue }}</span>
                      </div>
                      <!-- Acknowledge and silence: Alertmanager silences on this
                           instance's labels (control_plane/alert_silences.py). -->
                      <div
                        v-if="!rule.is_expected"
                        class="flex flex-wrap items-center gap-2 pt-0.5"
                        :data-testid="`alert-hold-${rule.name}-${idx}`"
                      >
                        <template v-if="alert.silence">
                          <span class="font-medium" data-testid="alert-hold-state">
                            {{ holdText(alert.silence) }}
                          </span>
                          <span v-if="alert.silence.comment" class="text-muted-foreground">
                            "{{ alert.silence.comment }}"
                          </span>
                          <Button
                            variant="outline"
                            size="xs"
                            :disabled="!canHold || holdBusy"
                            :title="canHold ? undefined : ALERTS_WRITE_NEEDED"
                            data-testid="alert-end-hold"
                            @click="endHold(alert.silence)"
                          >
                            <Undo2 class="h-3 w-3 mr-1" />
                            {{ alert.silence.kind === 'acknowledged' ? 'Unacknowledge' : 'End silence' }}
                          </Button>
                        </template>
                        <template v-else>
                          <Button
                            variant="outline"
                            size="xs"
                            :disabled="!canHold || holdBusy"
                            :title="canHold ? 'Mark as known: no notifications while it is active' : ALERTS_WRITE_NEEDED"
                            data-testid="alert-acknowledge"
                            @click="openHoldDialog('acknowledged', rule, alert)"
                          >
                            <Check class="h-3 w-3 mr-1" />
                            Acknowledge
                          </Button>
                          <Button
                            variant="outline"
                            size="xs"
                            :disabled="!canHold || holdBusy"
                            :title="canHold ? 'No notifications for a fixed time' : ALERTS_WRITE_NEEDED"
                            data-testid="alert-silence"
                            @click="openHoldDialog('silenced', rule, alert)"
                          >
                            <BellOff class="h-3 w-3 mr-1" />
                            Silence
                          </Button>
                        </template>
                      </div>
                    </div>
                  </div>
                </div>
                <Button
                  v-if="ruleIsActiveError(rule) && featureEnabled('devops_agent')"
                  variant="outline"
                  size="xs"
                  class="shrink-0"
                  @click="investigateAlertWithAgent(group.name, rule)"
                >
                  <Bot class="h-3.5 w-3.5 mr-1" />
                  Investigate
                </Button>
              </div>
            </div>
            </div>
          </div>
        </div>
      </div>
    </template>

    <Dialog :open="holdDialog !== null" @update:open="open => { if (!open) holdDialog = null }">
      <DialogContent v-if="holdDialog" class="max-w-md" data-testid="alert-hold-dialog">
        <DialogHeader>
          <DialogTitle>
            {{ holdDialog.kind === 'acknowledged' ? 'Acknowledge' : 'Silence' }} {{ holdDialog.ruleName }}
          </DialogTitle>
          <DialogDescription>
            <template v-if="holdDialog.kind === 'acknowledged'">
              Marks this alert as known. It sends no notifications and leaves the alert count
              while it is active, and ends about 15 minutes after the alert resolves, so a new
              occurrence shows as new.
            </template>
            <template v-else>
              This alert sends no notifications and leaves the alert count for the time you
              choose, also when it resolves and fires again meanwhile.
            </template>
          </DialogDescription>
        </DialogHeader>
        <div class="space-y-3">
          <div v-if="holdDialog.kind === 'silenced'" class="space-y-1">
            <label class="text-sm font-medium" for="alert-silence-duration">For</label>
            <Select v-model="holdDialog.durationMinutes">
              <SelectTrigger id="alert-silence-duration" class="h-8 text-xs" data-testid="alert-silence-duration">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem
                  v-for="option in SILENCE_DURATIONS"
                  :key="option.minutes"
                  :value="String(option.minutes)"
                >
                  {{ option.label }}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div class="space-y-1">
            <label class="text-sm font-medium" for="alert-hold-comment">Note (optional)</label>
            <Textarea
              id="alert-hold-comment"
              v-model="holdDialog.comment"
              rows="3"
              placeholder="What is known, who works on it"
              data-testid="alert-hold-comment"
            />
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" @click="holdDialog = null">Cancel</Button>
          <Button :disabled="holdBusy" data-testid="alert-hold-confirm" @click="confirmHold">
            {{ holdDialog.kind === 'acknowledged' ? 'Acknowledge' : 'Silence' }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
// The absence marker for a rule that declares no severity label: presentation only,
// the API carries no value.
const NO_SEVERITY = 'N/A'
import { formatDuration } from '@/utils/formatDate'
import { computed, ref, onMounted, onBeforeUnmount, nextTick, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { Bell, BellOff, BellRing, Bot, Check, RefreshCw, AlertCircle, Info, Undo2 } from 'lucide-vue-next'
import { toast } from 'vue-sonner'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Textarea } from '@/components/ui/textarea'
import { useAuthStore } from '@/stores/auth'
import { showFailureToast } from '@/utils/error'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import {
  acknowledgeAlert,
  endAlertSilence,
  silenceAlert,
  useAlerts,
  type ActiveAlert,
  type AlertRule,
  type AlertRuleGroup,
  type AlertSilence,
} from '@/composables/useAlerts'
import { RouteNames } from '@/router/route-names'
import { useLiveStream } from '@/stores/liveStats'
import { inferenceNodeDisplayName } from '@/utils/inferenceNodeStatus'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

const router = useRouter()
/** The DevOps Agent is a development checkout feature (feature flag devops_agent). */
const { featureEnabled } = useControlPlaneFacts()
const { groups, loading, error, silenceStateError, fetchAlertRules } = useAlerts()
const auth = useAuthStore()
// Every inference node, for the node filter: the page owns the subscription.
const nodeInventory = useLiveStream('inference_node_inventory')

// --- Title counts ---
// Counts every rule VMAlert reports, independent of the list filter.
// OK = not actively in trouble: NORMAL rules plus expected rules in any
// state (an always-firing heartbeat is fine by definition). Active errors
// (firing or pending, not expected) are bucketed by severity; "other"
// catches nonstandard severities so the buckets always sum to the total.
const alertStateCounts = computed(() => {
  const rules = groups.value.flatMap(group => group.rules)
  return {
    ok: rules.filter(rule => !ruleIsActiveError(rule) && !ruleIsHeld(rule)).length,
    held: rules.filter(ruleIsHeld).length,
    ...activeErrorCountsBySeverity(rules),
  }
})

// --- Severity: the one source of alert colors ---
// Color always means severity, everywhere on the page (title counts, list,
// index, node filter): red critical, amber warning, neutral for any other
// severity or none declared. Firing versus pending is told by the state
// badge's text, never by a color of its own.

type SeverityBucket = 'critical' | 'warning' | 'other'
const SEVERITY_BUCKETS: SeverityBucket[] = ['critical', 'warning', 'other']

function severityBucket(severity: string | null | undefined): SeverityBucket {
  if (severity === 'critical' || severity === 'warning') return severity
  return 'other'
}

const SEVERITY_TEXT_CLASS: Record<SeverityBucket, string> = {
  critical: 'text-red-500',
  warning: 'text-amber-500',
  other: 'text-foreground',
}

const SEVERITY_DOT_CLASS: Record<SeverityBucket, string> = {
  critical: 'bg-red-500',
  warning: 'bg-amber-500',
  other: 'bg-foreground/60',
}

const SEVERITY_COUNT_DOT_CLASS: Record<SeverityBucket, string> = {
  critical: 'bg-red-500 text-white',
  warning: 'bg-amber-500 text-black',
  other: 'bg-foreground/60 text-background',
}

const SEVERITY_BADGE_VARIANT: Record<SeverityBucket, 'destructive' | 'warning' | 'secondary'> = {
  critical: 'destructive',
  warning: 'warning',
  other: 'secondary',
}

const SEVERITY_BOX_CLASS: Record<SeverityBucket, string> = {
  critical: 'bg-destructive/10 text-destructive',
  warning: 'bg-amber-500/10 text-amber-600 dark:text-amber-500',
  other: 'bg-muted text-foreground',
}

function activeErrorCountsBySeverity(rules: AlertRule[]): Record<SeverityBucket, number> {
  const counts: Record<SeverityBucket, number> = { critical: 0, warning: 0, other: 0 }
  for (const rule of rules.filter(ruleIsActiveError)) counts[severityBucket(rule.severity)]++
  return counts
}

// --- List filter (upper-right dropdown) ---
// The same words as the title counts: each count selects its own value.

type AlertListFilter = 'all' | 'held' | SeverityBucket
const alertListFilter = ref<AlertListFilter>('all')
const alertListFilterLabel = computed(() => {
  if (alertListFilter.value === 'other') return 'other-severity'
  if (alertListFilter.value === 'held') return 'acknowledged or silenced'
  return alertListFilter.value
})

// A rule counts as an error when it is actively in trouble (firing or
// pending) AND is not an expected-to-fire rule (e.g. the Watchdog heartbeat,
// backend-classified via is_expected).
function ruleIsActive(rule: AlertRule): boolean {
  return (rule.state === 'firing' || rule.state === 'pending') && !rule.is_expected
}

/** Every active instance of the rule is acknowledged or silenced: known, so it is
 * not counted as an open error. */
function ruleIsHeld(rule: AlertRule): boolean {
  return (
    ruleIsActive(rule) &&
    rule.active_alerts.length > 0 &&
    rule.active_alerts.every(alert => Boolean(alert.silence))
  )
}

/** An active error that nobody has acknowledged or silenced yet. */
function ruleIsActiveError(rule: AlertRule): boolean {
  return ruleIsActive(rule) && !ruleIsHeld(rule)
}

// A severity filter keeps the active-error rules of that severity and drops
// groups left empty.
// Applied before categorization so the sidebar TOC, category sections, and
// firing counts all stay consistent.
const filteredGroups = computed<AlertRuleGroup[]>(() => {
  const byError =
    alertListFilter.value === 'all'
      ? groups.value
      : groups.value
          .map(group => ({
            ...group,
            rules: group.rules.filter(rule =>
              alertListFilter.value === 'held'
                ? ruleIsHeld(rule)
                : ruleIsActiveError(rule) && severityBucket(rule.severity) === alertListFilter.value,
            ),
          }))
          .filter(group => group.rules.length > 0)
  if (nodeFilter.value === 'all') return byError
  // A node narrows to the rules with instances on that node, and inside
  // those rules to that node's instances. Rules that never fired stay out:
  // a node view answers "what is wrong THERE", not "what is watching there".
  // The rule-level state badge keeps its worst-instance state, which may
  // come from another node's instance -- the instance rows below it are the
  // per-node truth.
  return byError
    .map(group => ({
      ...group,
      rules: group.rules
        .filter(rule => rule.active_alerts.some(a => instanceNodeKey(a) === nodeFilter.value))
        .map(rule => ({
          ...rule,
          active_alerts: rule.active_alerts.filter(
            a => instanceNodeKey(a) === nodeFilter.value,
          ),
        })),
    }))
    .filter(group => group.rules.length > 0)
})

// --- Node filter ---

const nodeFilter = ref<string>('all')

/** The inference node an alert instance belongs to: its id label, which the
 * node's own metrics carry; empty for an alert about no node. */
function instanceNodeKey(alert: ActiveAlert): string {
  return alert.labels['inference_node_id'] ?? ''
}

interface NodeOption {
  key: string
  name: string
  critical: number
  warning: number
}

// One entry per inference node the control plane knows, from the node
// inventory -- every node, whatever its alerts, so the filter never vanishes
// when all is well and never drops a healthy node. Each carries its active
// error instance counts. Severity and expectedness come from the labels: the
// backend classifies rules, but an instance carries its own severity label,
// and info/none severities are expected-to-fire by contract.
const nodeOptions = computed<NodeOption[]>(() => {
  const nodes = Object.values(nodeInventory.inferenceNodeInventory?.inference_nodes_by_id ?? {})
  const byKey = new Map<string, NodeOption>(
    nodes.map(node => [node.inference_node_id, {
      key: node.inference_node_id,
      name: inferenceNodeDisplayName(node.overview),
      critical: 0,
      warning: 0,
    }]),
  )
  for (const alert of groups.value.flatMap(group => group.rules.flatMap(rule => rule.active_alerts))) {
    const option = byKey.get(instanceNodeKey(alert))
    if (!option) continue
    const severity = alert.labels['severity'] ?? ''
    const activeError =
      (alert.state === 'firing' || alert.state === 'pending') &&
      severity !== 'info' &&
      severity !== 'none' &&
      !alert.silence
    if (activeError && severity === 'critical') option.critical++
    if (activeError && severity === 'warning') option.warning++
  }
  return [...byKey.values()].sort((a, b) => a.name.localeCompare(b.name))
})

// Why the node filter has nothing to choose, in operator words.
const nodeFilterUnavailableReason = computed<string>(() =>
  nodeInventory.inferenceNodeInventory === null
    ? 'The list of inference nodes is still loading.'
    : 'No inference node is registered with this control plane yet. Add one on the Servers page.',
)

// A node that leaves the inventory (removed) drops out of the filter: reset
// to all nodes rather than showing an empty list that reads as "nothing
// wrong anywhere".
watch(nodeOptions, options => {
  if (nodeFilter.value !== 'all' && !options.some(o => o.key === nodeFilter.value)) {
    nodeFilter.value = 'all'
  }
})

// --- Alert categories ---

interface AlertCategory {
  label: string
  groups: AlertRuleGroup[]
}

// The categories the page groups the alert rule groups into, in this order, each naming
// its groups exactly as the control plane's rule files name them. Every group shipped
// today has a category; 'Other' below is only the safety net for a group added later
// (a group is never dropped), and stays invisible until then.
const CATEGORY_RULES: { label: string; groups: string[] }[] = [
  { label: 'GPUs', groups: ['gpu-health'] },
  { label: 'Models', groups: ['model-serving', 'model-test-requests'] },
  {
    label: 'Inference nodes',
    groups: ['inference-node-service', 'inference-node-resources', 'inference-node-events', 'metrics-delivery'],
  },
  { label: 'API gateway', groups: ['api-gateway', 'api-gateway-connection'] },
  { label: 'Control plane', groups: ['control-plane-requests', 'certificates', 'alerting'] },
]

const categorizedGroups = computed<AlertCategory[]>(() => {
  const matched = new Set<string>()
  const categories: AlertCategory[] = []

  for (const rule of CATEGORY_RULES) {
    const categoryGroups = filteredGroups.value.filter(g => rule.groups.includes(g.name))
    if (categoryGroups.length > 0) {
      categories.push({ label: rule.label, groups: categoryGroups })
      categoryGroups.forEach(g => matched.add(g.name))
    }
  }

  const uncategorized = filteredGroups.value.filter(g => !matched.has(g.name))
  if (uncategorized.length > 0) {
    categories.push({ label: 'Other', groups: uncategorized })
  }

  return categories
})

// --- Sidebar TOC scroll tracking ---

const activeSectionId = ref<string>('')
let intersectionObserver: IntersectionObserver | null = null

function slugify(text: string): string {
  return text.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/(^-|-$)/g, '')
}

function setupIntersectionObserver() {
  cleanupIntersectionObserver()

  const visibleSections = new Map<string, number>()

  intersectionObserver = new IntersectionObserver(
    (entries) => {
      for (const entry of entries) {
        const sectionId = entry.target.id
        if (entry.isIntersecting) {
          visibleSections.set(sectionId, entry.boundingClientRect.top)
        } else {
          visibleSections.delete(sectionId)
        }
      }

      if (visibleSections.size > 0) {
        let topMostId = ''
        let topMostY = Infinity
        for (const [sectionId, topValue] of visibleSections) {
          if (topValue < topMostY) {
            topMostY = topValue
            topMostId = sectionId
          }
        }
        if (topMostId) {
          activeSectionId.value = topMostId
        }
      }
    },
    { rootMargin: '-10% 0px -60% 0px', threshold: 0 },
  )

  const sections = document.querySelectorAll('.toc-section')
  for (const section of sections) {
    intersectionObserver.observe(section)
  }
}

function cleanupIntersectionObserver() {
  if (intersectionObserver) {
    intersectionObserver.disconnect()
    intersectionObserver = null
  }
}

watch(
  () => categorizedGroups.value,
  async () => {
    await nextTick()
    setupIntersectionObserver()
    if (!activeSectionId.value && categorizedGroups.value.length > 0) {
      activeSectionId.value = `cat-${slugify(categorizedGroups.value[0].label)}`
    }
  },
)

onMounted(() => {
  void fetchAlertRules()
})

onBeforeUnmount(() => {
  cleanupIntersectionObserver()
})

function scrollToSection(sectionId: string) {
  const element = document.getElementById(sectionId)
  if (element) {
    element.scrollIntoView({ behavior: 'smooth', block: 'start' })
    activeSectionId.value = sectionId
  }
}

// Active error counts per severity, the same counting as the title:
// expected rules are excluded, so an always-firing heartbeat never makes a
// category look broken.
function categoryActiveErrorCounts(category: AlertCategory): Record<SeverityBucket, number> {
  return activeErrorCountsBySeverity(category.groups.flatMap(group => group.rules))
}

function groupActiveErrorCounts(group: AlertRuleGroup): Record<SeverityBucket, number> {
  return activeErrorCountsBySeverity(group.rules)
}

function stateIndicatorClass(rule: AlertRule): string {
  // Expected rules never get the alarm colors: active shows as a calm blue
  // dot (visibly alive, not a problem).
  if (rule.is_expected && rule.state !== 'inactive') {
    return 'bg-sky-500/70'
  }
  if (ruleIsHeld(rule)) return 'bg-muted-foreground/50'
  if (ruleIsActiveError(rule)) return SEVERITY_DOT_CLASS[severityBucket(rule.severity)]
  // VMAlert 'inactive' = evaluated and currently healthy. Green, not gray:
  // a gray dot reads as "disabled", but every listed rule is being watched.
  return 'bg-green-500/80'
}

function stateBadgeVariant(rule: AlertRule): 'destructive' | 'warning' | 'secondary' {
  if (!ruleIsActiveError(rule)) return 'secondary'
  return SEVERITY_BADGE_VARIANT[severityBucket(rule.severity)]
}

function stateBadgeText(rule: AlertRule): string {
  // An active expected rule reads EXPECTED instead of a red FIRING
  if (rule.is_expected && rule.state !== 'inactive') return 'EXPECTED'
  // VMAlert's 'inactive' means "evaluated, condition false" -- i.e. healthy.
  // Displayed as NORMAL (same wording as Grafana) because INACTIVE reads
  // like the rule is disabled. Display mapping only; the backend keeps
  // VMAlert's raw state value.
  if (rule.state === 'inactive') return 'NORMAL'
  if (ruleIsHeld(rule)) {
    return rule.active_alerts.every(alert => alert.silence?.kind === 'acknowledged')
      ? 'ACKNOWLEDGED'
      : 'SILENCED'
  }
  return rule.state.toUpperCase()
}

// An instance carries its own severity label; the rule's severity is the
// fallback when the instance has none.
function instanceBoxClass(alert: ActiveAlert, rule: AlertRule): string {
  if (alert.silence) return 'bg-muted text-muted-foreground'
  if (rule.is_expected) return 'bg-muted text-muted-foreground'
  return SEVERITY_BOX_CLASS[severityBucket(alert.labels['severity'] ?? rule.severity)]
}

// Labels already visible on the rule row (rule name, group header, severity
// badge) -- repeating them on every instance block is pure noise. The node
// name is shown in the instance header line, so it is redundant here too;
// the node's id stays as a chip (the join key, deliberately kept visible).
const REDUNDANT_INSTANCE_LABELS = new Set([
  'alertname',
  'alertgroup',
  'severity',
  'inference_node',
])

function instanceLabels(alert: ActiveAlert): Array<[string, string]> {
  return Object.entries(alert.labels).filter(
    ([labelName]) => !REDUNDANT_INSTANCE_LABELS.has(labelName),
  )
}

// Rule-level description is the raw template ("{{ $labels.job }}..."); the
// instance annotation is vmalert's rendered version. Only show it when the
// rendering actually substituted something, to avoid duplicating static text.
function renderedInstanceDescription(rule: AlertRule, alert: ActiveAlert): string {
  const rendered = alert.annotations?.description ?? ''
  return rendered && rendered !== rule.description ? rendered : ''
}

// summary/description are rendered elsewhere; everything else the rule author
// attached (e.g. runbook_url) is shown verbatim so no information stays hidden
function extraInstanceAnnotations(alert: ActiveAlert): Array<[string, string]> {
  return Object.entries(alert.annotations ?? {}).filter(
    ([annotationName]) => annotationName !== 'summary' && annotationName !== 'description',
  )
}

function isHttpUrl(value: string): boolean {
  return value.startsWith('http://') || value.startsWith('https://')
}

function buildAlertInvestigationPrompt(groupName: string, rule: AlertRule): string {
  const promptLines: string[] = [
    rule.state === 'pending'
      ? `The alert "${rule.name}" is pending: its condition holds now, but not yet for the time the rule waits before it fires. Investigate the root cause using your available APIs and tools (metrics queries, logs, cluster and pod state) and report your findings.`
      : `The alert "${rule.name}" is firing. Investigate the root cause using your available APIs and tools (metrics queries, logs, cluster and pod state) and report your findings.`,
    '',
    'Alert details:',
    `- Rule group: ${groupName}`,
    `- State: ${rule.state}`,
    `- Severity: ${rule.severity ?? 'not declared by the rule'}`,
  ]
  if (rule.summary) promptLines.push(`- Summary: ${rule.summary}`)
  if (rule.description) promptLines.push(`- Description: ${rule.description}`)
  if (rule.expression) promptLines.push(`- PromQL expression: ${rule.expression}`)
  if (rule.for_seconds > 0) {
    promptLines.push(`- For duration: ${formatDuration(rule.for_seconds)}`)
  }
  if (rule.active_alerts.length > 0) {
    promptLines.push('', 'Active instances:')
    for (const activeAlert of rule.active_alerts) {
      const labelPairs = Object.entries(activeAlert.labels)
        .map(([labelName, labelValue]) => `${labelName}="${labelValue}"`)
        .join(', ')
      const instanceParts = [`${activeAlert.state || 'firing'} since ${activeAlert.active_at}`]
      if (activeAlert.value) instanceParts.push(`value: ${activeAlert.value}`)
      if (labelPairs) instanceParts.push(`labels: {${labelPairs}}`)
      const renderedDescription = renderedInstanceDescription(rule, activeAlert)
      if (renderedDescription) instanceParts.push(`description: ${renderedDescription}`)
      promptLines.push(`- ${instanceParts.join('; ')}`)
    }
  }
  return promptLines.join('\n')
}

// Opens the DevOps agent page without a thread id (= new chat) and hands the
// investigation prompt over as a query param. AgentPage consumes and strips
// the param on arrival, then auto-sends it once the backend mints the thread.
function investigateAlertWithAgent(groupName: string, rule: AlertRule) {
  router.push({
    name: RouteNames.DevopsAgent,
    query: { investigatePrompt: buildAlertInvestigationPrompt(groupName, rule) },
  })
}

// --- Acknowledge and silence ---------------------------------------------------------

const ALERTS_WRITE_NEEDED =
  'Acknowledging and silencing alerts needs the permission alerts:write (the Operator or Administrator role).'

const SILENCE_DURATIONS: { minutes: number; label: string }[] = [
  { minutes: 60, label: '1 hour' },
  { minutes: 4 * 60, label: '4 hours' },
  { minutes: 24 * 60, label: '1 day' },
  { minutes: 7 * 24 * 60, label: '1 week' },
]

const canHold = computed(() => auth.can('alerts:write'))
const holdBusy = ref(false)

interface HoldDialog {
  kind: 'acknowledged' | 'silenced'
  ruleName: string
  labels: Record<string, string>
  comment: string
  // A string: the select's value; sent as a number
  durationMinutes: string
}

const holdDialog = ref<HoldDialog | null>(null)

function openHoldDialog(kind: HoldDialog['kind'], rule: AlertRule, alert: ActiveAlert): void {
  holdDialog.value = {
    kind,
    ruleName: rule.name,
    labels: { ...alert.labels },
    comment: '',
    durationMinutes: String(SILENCE_DURATIONS[1].minutes),
  }
}

async function confirmHold(): Promise<void> {
  const dialog = holdDialog.value
  if (dialog === null) return
  holdBusy.value = true
  try {
    if (dialog.kind === 'acknowledged') {
      await acknowledgeAlert(dialog.labels, dialog.comment)
      toast.success(`${dialog.ruleName} acknowledged`)
    } else {
      await silenceAlert(dialog.labels, Number(dialog.durationMinutes), dialog.comment)
      toast.success(`${dialog.ruleName} silenced`)
    }
    holdDialog.value = null
    await fetchAlertRules()
  } catch (err) {
    showFailureToast(
      dialog.kind === 'acknowledged' ? 'The alert was not acknowledged' : 'The alert was not silenced',
      err,
    )
  } finally {
    holdBusy.value = false
  }
}

async function endHold(silence: AlertSilence): Promise<void> {
  holdBusy.value = true
  try {
    await endAlertSilence(silence.silence_id)
    toast.success(silence.kind === 'acknowledged' ? 'Acknowledgement taken back' : 'Silence ended')
    await fetchAlertRules()
  } catch (err) {
    showFailureToast('The silence was not ended', err)
  } finally {
    holdBusy.value = false
  }
}

function holdText(silence: AlertSilence): string {
  if (silence.kind === 'acknowledged') return `Acknowledged by ${silence.created_by}`
  return `Silenced by ${silence.created_by} until ${formatTimestamp(silence.ends_at)}`
}

function formatTimestamp(ts: string): string {
  if (!ts) return ''
  const date = new Date(ts)
  return date.toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  })
}
</script>

<style scoped>
.toc-link {
  display: block;
  padding: 4px 8px;
  border-left: 2px solid transparent;
  border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  text-decoration: none;
  transition: all 0.15s ease;
}

.toc-category {
  font-size: 0.8125rem;
  font-weight: 600;
  color: var(--foreground);
}

.toc-group {
  font-size: 0.75rem;
  font-weight: 400;
  color: var(--muted-foreground);
  padding-left: 1.25rem;
}

.toc-link:hover {
  color: var(--primary);
  background-color: var(--accent);
}

.toc-active {
  border-left-color: var(--primary);
  color: var(--primary) !important;
  background-color: var(--accent);
}
</style>
