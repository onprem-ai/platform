<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="flex max-h-[85vh] flex-col p-0 max-w-3xl" data-testid="deploy-profile-check-dialog">
      <DialogHeader class="px-6 pt-6 pb-3">
        <DialogTitle>Check results · {{ profileName }}</DialogTitle>
        <DialogDescription>
          What the control plane checked in this model's deploy profile. Errors and warnings
          are information: none of them prevents a deploy.
        </DialogDescription>
      </DialogHeader>

      <div class="min-h-0 flex-1 space-y-4 overflow-y-auto px-6 pb-6 text-sm">
        <div v-if="report === null && failure === null" class="flex justify-center py-8">
          <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="deploy-profile-check-loading" />
        </div>

        <ApiFailureMessage
          v-if="failure !== null"
          :failure="failure"
          data-testid="deploy-profile-check-failure"
          class="rounded-md border border-destructive/50 bg-destructive/10 p-3 text-xs text-destructive"
        />

        <template v-if="report !== null">
          <section
            v-for="group in problemGroups"
            :key="group.severity"
            :data-testid="`deploy-profile-check-${group.severity}s`"
          >
            <h3 class="mb-1.5 flex items-center gap-1.5 text-xs font-medium uppercase tracking-wide text-muted-foreground">
              <component :is="group.icon" class="h-3.5 w-3.5" :class="group.iconClass" />
              {{ group.label }} ({{ group.problems.length }})
            </h3>
            <p v-if="group.problems.length === 0" class="text-xs text-muted-foreground">None.</p>
            <ul v-else class="space-y-2">
              <li
                v-for="problem in group.problems"
                :key="`${problem.rule_id}-${problem.file}-${problem.line}-${problem.message}`"
                class="rounded-md border p-2 text-xs"
              >
                <div class="select-text">{{ problem.message }}</div>
                <div v-if="problem.next_step" class="mt-1 select-text text-muted-foreground">
                  Next step: {{ problem.next_step }}
                </div>
                <div class="mt-1 flex items-center gap-2">
                  <span class="min-w-0 flex-1 font-mono text-[11px] text-muted-foreground">
                    {{ placeOf(problem) }} · {{ problem.rule_id }}
                  </span>
                  <!-- Hands the finding to the DevOps agent in a new conversation, as the
                       Alerts page does for an alert. -->
                  <Button
                    v-if="featureEnabled('devops_agent')"
                    variant="outline"
                    size="xs"
                    class="shrink-0"
                    :data-testid="`deploy-profile-check-investigate-${problem.rule_id}`"
                    @click="investigate(problem)"
                  >
                    <Bot class="mr-1 h-3.5 w-3.5" />
                    Investigate
                  </Button>
                </div>
              </li>
            </ul>
          </section>

          <section data-testid="deploy-profile-check-passed">
            <h3 class="mb-1.5 flex items-center gap-1.5 text-xs font-medium uppercase tracking-wide text-muted-foreground">
              <CheckCircle2 class="h-3.5 w-3.5 text-emerald-600" />
              Passed ({{ report.passed.length }})
            </h3>
            <p v-if="report.passed.length === 0" class="text-xs text-muted-foreground">None.</p>
            <ul v-else class="space-y-0.5 text-xs">
              <li v-for="result in report.passed" :key="result.rule_id">{{ result.title }}</li>
            </ul>
          </section>

          <section data-testid="deploy-profile-check-not-checked">
            <h3 class="mb-1.5 flex items-center gap-1.5 text-xs font-medium uppercase tracking-wide text-muted-foreground">
              <MinusCircle class="h-3.5 w-3.5 text-muted-foreground" />
              Not checked ({{ report.not_checked.length }})
            </h3>
            <p v-if="report.not_checked.length === 0" class="text-xs text-muted-foreground">None.</p>
            <ul v-else class="space-y-0.5 text-xs">
              <li v-for="result in report.not_checked" :key="result.rule_id">
                {{ result.title }}<span class="text-muted-foreground">: {{ result.reason }}</span>
              </li>
            </ul>
          </section>

          <ApiFailureMessage
            v-if="report.error_report_id !== null"
            :failure="{ message: 'A rule of the checker failed; this is a defect, not a problem of the profile.', errorReportId: report.error_report_id }"
            class="rounded-md border p-2 text-xs"
          />
        </template>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * One deploy profile's check report (#186): its errors, warnings and hints, the rules
 * that passed and the ones that could not run. Opened from the warning triangle on a
 * model card and from "Check results" in its menu. Read when opened, never cached here:
 * the control plane computes the report.
 */
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { AlertCircle, AlertTriangle, Bot, CheckCircle2, Info, Loader2, MinusCircle } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { RouteNames } from '@/router/route-names'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import { fetchDeployProfileCheck, type CheckProblem, type CheckReport } from '@/utils/deployProfileChecks'

const props = defineProps<{
  open: boolean
  modelCatalogId: string
  deployProfilePath: string
  profileName: string
}>()
const emit = defineEmits<{ 'update:open': [value: boolean] }>()

const report = ref<CheckReport | null>(null)
const failure = ref<ApiFailure | null>(null)
let requestSequence = 0

async function load(): Promise<void> {
  const sequence = ++requestSequence
  report.value = null
  failure.value = null
  try {
    const answer = await fetchDeployProfileCheck(props.modelCatalogId, props.deployProfilePath)
    if (sequence === requestSequence) report.value = answer
  } catch (error) {
    if (sequence === requestSequence) failure.value = apiFailureOf(error, 'The check results could not be read')
  }
}

watch(
  () => [props.open, props.modelCatalogId, props.deployProfilePath] as const,
  ([open]) => {
    if (open) void load()
  },
  { immediate: true },
)

const problemGroups = computed(() => {
  const problems = report.value?.problems ?? []
  return [
    { severity: 'error', label: 'Errors', icon: AlertCircle, iconClass: 'text-destructive' },
    { severity: 'warning', label: 'Warnings', icon: AlertTriangle, iconClass: 'text-amber-600' },
    { severity: 'hint', label: 'Hints', icon: Info, iconClass: 'text-muted-foreground' },
  ].map(group => ({ ...group, problems: problems.filter(problem => problem.severity === group.severity) }))
})

const router = useRouter()
const { featureEnabled } = useControlPlaneFacts()

/** The first message of the agent's new conversation: what the checker found, where,
 * and how to check the fix with the same checker. */
function investigationPrompt(problem: CheckProblem): string {
  const lines = [
    `The deploy profile checker reports a ${problem.severity} on the deploy profile "${props.deployProfilePath}" ` +
      `(${props.profileName}) of the model catalog "${props.modelCatalogId}". Find out why, ` +
      'propose a fix, and make it once I confirm.',
    '',
    'The finding:',
    `- Rule: ${problem.rule_id}`,
    `- Severity: ${problem.severity}`,
    `- Where: ${placeOf(problem)}`,
    `- Message: ${problem.message}`,
  ]
  if (problem.next_step) lines.push(`- Next step the checker names: ${problem.next_step}`)
  if (report.value?.model_catalog_revision_id) {
    lines.push(`- Catalog revision checked: ${report.value.model_catalog_revision_id}`)
  }
  const others = (report.value?.problems ?? []).filter((other) => other !== problem)
  if (others.length > 0) {
    lines.push('', 'The other findings of the same check:')
    for (const other of others) lines.push(`- ${other.severity} ${other.rule_id} (${placeOf(other)}): ${other.message}`)
  }
  lines.push(
    '',
    'How to work on it:',
    `- Read the profile's files: model_catalog_read, operation catalogs_files_read (model_catalog_id "${props.modelCatalogId}").`,
    '- Look for a skill that fits the rule: agent_skills_read, operation list (for GPU memory and bookings: measure-gpu-memory).',
    "- A catalog that follows an upstream takes no changes: work in a draft or a copy, as the skill says.",
    // What counts as fixed is the skill's and the checker's to say, never this text's:
    // a goal stated here once asked for a finding no profile could clear.
    `- Check the fix with the same checker: model_catalog_read, operation deploy_profiles_check, with model_catalog_id "${props.modelCatalogId}" and deploy_profile_path "${props.deployProfilePath}". ` +
      'Check again after every change you commit, and tell me what the check says then, ' +
      'with every finding the change added or removed.',
    '- Each change needs my confirmation first, a change a later check asks for too.',
  )
  return lines.join('\n')
}

function investigate(problem: CheckProblem): void {
  emit('update:open', false)
  void router.push({ name: RouteNames.DevopsAgent, query: { investigatePrompt: investigationPrompt(problem) } })
}

function placeOf(problem: CheckProblem): string {
  if (problem.file === null) return 'the profile'
  return problem.line === null ? problem.file : `${problem.file}:${problem.line}`
}
</script>
