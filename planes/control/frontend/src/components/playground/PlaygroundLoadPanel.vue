<script setup lang="ts">
import { computed, onBeforeUnmount, onDeactivated, reactive, ref, watch } from 'vue'
import { ArrowUpRight, Info, Loader2 } from 'lucide-vue-next'
import { RouterLink } from 'vue-router'
import { Switch } from '@/components/ui/switch'
import { RouteNames } from '@/router/route-names'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import { MAX_TOKENS_UPPER_BOUND } from '@/composables/usePlaygroundChat'
import type { PlaygroundGatewayContext } from './playground-gateway-context'
import PlaygroundErrorMessage from './PlaygroundErrorMessage.vue'
import { initialLoadStats, invalidPlan, MAX_DELAY_MS, MAX_PARALLEL, runLoad, type LoadPlan } from './playground-load'

const props = defineProps<{ model: PlaygroundModel; gatewayContext: PlaygroundGatewayContext | null }>()
const plan = reactive<LoadPlan>({
  parallel: 4, ignoreEos: true,
  delayMs: { enabled: false, from: 250, to: 1000, distribution: 'uniform' },
  prefill: { from: 128, to: 1024, distribution: 'log-uniform' },
  decode: { from: 32, to: 256, distribution: 'uniform' },
})
const ranges = computed(() => [
  { label: 'Prefill', unit: 'tokens', range: plan.prefill, min: 1, max: MAX_TOKENS_UPPER_BOUND, disabled: false },
  { label: 'Decode', unit: 'tokens', range: plan.decode, min: 1, max: MAX_TOKENS_UPPER_BOUND, disabled: false },
  { label: 'Time between requests', unit: 'ms', range: plan.delayMs, disabled: !plan.delayMs.enabled,
    min: plan.delayMs.distribution === 'uniform' ? 0 : 1, max: MAX_DELAY_MS },
])
const stats = ref(initialLoadStats())
let controller: AbortController | null = null
const busy = computed(() => ['Calibrating', 'Running'].includes(stats.value.phase))
const problem = computed(() => {
  const invalid = invalidPlan(plan, props.model.contextLength)
  if (invalid) return invalid
  if (!props.gatewayContext) return 'Choose a gateway endpoint and API gateway key above.'
  if (props.model.availability === 'NOT_SERVING' || props.model.availability === 'DEPLOYING') {
    return props.model.availabilityReason || 'Wait for the model to start serving.'
  }
  return null
})
const reason = computed(() => problem.value ?? stats.value.pausedReason)
async function setEnabled(enabled: boolean) {
  if (!enabled) return stop()
  if (controller || !props.gatewayContext || problem.value) return
  stats.value = initialLoadStats()
  controller = new AbortController()
  try {
    await runLoad(plan, props.gatewayContext, props.model.aiModelId, controller, stats.value, () => problem.value)
  } finally {
    controller = null
  }
}

function stop() { controller?.abort() }
watch(() => [props.gatewayContext?.endpoint.baseUrl, props.gatewayContext?.apiKey.key, props.model.aiModelId],
  (next, previous) => { if (next.some((value, i) => value !== previous[i])) stop() })
onBeforeUnmount(stop)
onDeactivated(stop)
const average = (sum: number) => stats.value.completed ? Math.round(sum / stats.value.completed).toLocaleString() : 'N/A'
const field = 'h-9 w-full min-w-0 rounded-md border border-input bg-background px-2 text-sm tabular-nums focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-60'
</script>

<template>
  <div class="min-w-0 space-y-4">
    <section class="min-w-0 space-y-4 rounded-lg border bg-card p-4 shadow-card" aria-label="Load settings">
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="flex items-center gap-3">
          <label for="load-enabled" class="font-semibold">Load generator</label>
          <Switch id="load-enabled" :model-value="busy" :disabled="!busy && !!problem"
            :aria-describedby="reason ? 'load-problem' : 'load-description'" @update:model-value="setEnabled" />
          <span class="text-sm" :class="busy ? 'text-primary' : 'text-muted-foreground'">{{ busy ? 'On' : 'Off' }}</span>
        </div>
        <RouterLink :to="{ name: RouteNames.Traffic }" target="_blank" rel="noopener"
          class="inline-flex items-center gap-1 text-sm hover:underline">
          Open Traffic <ArrowUpRight class="size-4" />
        </RouterLink>
      </div>
      <p id="load-description" class="text-xs leading-relaxed text-muted-foreground">
        This tab continuously sends streaming chat requests to the selected gateway. Switching off or leaving cancels them.
      </p>
      <div class="flex flex-wrap items-center justify-between gap-3">
        <label class="flex items-center gap-3 whitespace-nowrap text-sm font-medium">
          Parallel requests
          <input v-model.number="plan.parallel" type="number" required min="1" :max="MAX_PARALLEL"
            :class="field" class="max-w-24 shrink-0" />
        </label>
        <div class="flex flex-wrap items-center gap-2">
          <Switch id="force-decode" v-model="plan.ignoreEos" />
          <label for="force-decode" class="text-sm">Request full decode length</label>
          <code class="text-xs text-muted-foreground">ignore_eos</code>
        </div>
      </div>
      <div class="divide-y border-y">
        <div v-for="{ label, range, unit, min, max, disabled } in ranges" :key="label"
          class="grid items-center gap-2 py-3 xl:grid-cols-[minmax(13rem,1fr)_2fr] xl:gap-4">
          <div class="flex flex-wrap items-center gap-2">
            <h3 class="text-sm font-medium">{{ label }} <span class="font-normal text-muted-foreground">({{ unit }})</span></h3>
            <Switch v-if="range === plan.delayMs" id="delay-enabled" v-model="plan.delayMs.enabled"
              :aria-label="label" aria-describedby="delay-description" />
          </div>
          <fieldset :disabled="disabled" class="grid min-w-0 grid-cols-2 gap-2 sm:grid-cols-[1.4fr_1fr_1fr]" :aria-label="label">
            <label class="col-span-2 min-w-0 space-y-1 text-xs text-muted-foreground sm:col-span-1">
              <span>Distribution</span>
              <select v-model="range.distribution" :aria-label="label + ' distribution'" :class="field" class="text-foreground">
                <option value="uniform">Uniform</option>
                <option value="log-uniform">Log-uniform</option>
              </select>
            </label>
            <label class="min-w-0 space-y-1 text-xs text-muted-foreground">
              <span>From</span>
              <input v-model.number="range.from" type="number" required :min="min" :max="max"
                :aria-label="label + ' from'" :class="field" class="text-foreground" />
            </label>
            <label class="min-w-0 space-y-1 text-xs text-muted-foreground">
              <span>To</span>
              <input v-model.number="range.to" type="number" required :min="min" :max="max"
                :aria-label="label + ' to'" :class="field" class="text-foreground" />
            </label>
          </fieldset>
        </div>
      </div>
      <div class="space-y-1 text-xs leading-relaxed text-muted-foreground">
        <p id="delay-description">Each worker waits after its response. Shortening or disabling the delay can release several workers at once.</p>
        <p>Changes apply to new requests. Lowering parallelism lets active requests finish. Equal bounds give a fixed target.</p>
        <p>Two initial requests estimate the token count for random words. Engines can stop early without <code>ignore_eos</code>.</p>
      </div>
      <p v-if="reason" id="load-problem" role="status" class="flex items-start gap-2 text-sm">
        <Info class="mt-0.5 size-4 shrink-0" />
        <span>{{ reason }} {{ busy ? 'New requests resume when the settings are valid.' : '' }}</span>
      </p>
    </section>
    <section class="min-w-0 space-y-4 rounded-lg border bg-card p-4 shadow-card" aria-label="Load results">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-3">
          <h2 class="font-semibold">Live totals</h2>
          <span role="status" class="flex items-center gap-1.5 text-xs text-muted-foreground">
            <Loader2 v-if="busy && !reason" class="size-3.5 animate-spin text-primary" />
            {{ busy && reason ? 'Paused' : stats.phase }}
          </span>
        </div>
        <span class="text-xs tabular-nums text-muted-foreground">{{ (stats.elapsedMs / 1000).toFixed(1) }} s elapsed</span>
      </div>
      <dl class="grid grid-cols-2 gap-4 sm:grid-cols-3 xl:grid-cols-5">
        <div v-for="item in [
          { name: 'In flight', value: stats.inFlight },
          { name: 'Waiting', value: stats.waiting },
          { name: 'Completed', value: stats.completed.toLocaleString() },
          { name: 'Mean prefill tokens', value: average(stats.input) },
          { name: 'Mean decode tokens', value: average(stats.output) },
        ]" :key="item.name">
          <dt class="text-xs text-muted-foreground">{{ item.name }}</dt>
          <dd class="mt-1 text-xl font-semibold tabular-nums">{{ item.value }}</dd>
        </div>
      </dl>
      <div class="flex flex-wrap gap-x-4 gap-y-1 border-t pt-3 text-xs tabular-nums text-muted-foreground">
        <span>{{ stats.failed }} failed</span>
        <span>{{ stats.cancelled }} cancelled</span>
      </div>
      <PlaygroundErrorMessage v-if="stats.error" :message="stats.error" />
    </section>
  </div>
</template>
