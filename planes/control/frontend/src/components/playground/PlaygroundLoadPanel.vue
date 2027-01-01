<script setup lang="ts">
import { computed, onBeforeUnmount, reactive, ref, watch } from 'vue'
import { ArrowUpRight, Loader2, Play, Square } from 'lucide-vue-next'
import { RouterLink } from 'vue-router'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import { RouteNames } from '@/router/route-names'
import type { PlaygroundModel } from '@/composables/usePlaygroundModels'
import { MAX_TOKENS_UPPER_BOUND } from '@/composables/usePlaygroundChat'
import type { PlaygroundGatewayContext } from './playground-gateway-context'
import PlaygroundErrorMessage from './PlaygroundErrorMessage.vue'
import { initialLoadStats, invalidPlan, MAX_PARALLEL, MAX_REQUESTS, runLoad, type LoadPlan } from './playground-load'

const props = defineProps<{ model: PlaygroundModel; gatewayContext: PlaygroundGatewayContext | null }>()
const plan = reactive<LoadPlan>({
  parallel: 4, total: 24, ignoreEos: true,
  prefill: { from: 128, to: 1024, distribution: 'log-uniform' },
  decode: { from: 32, to: 256, distribution: 'uniform' },
})
const ranges = [
  { label: 'Prefill', range: plan.prefill },
  { label: 'Decode', range: plan.decode },
]
const stats = ref(initialLoadStats())
const runTotal = ref(0)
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
async function start() {
  if (controller || !props.gatewayContext || problem.value) return
  stats.value = initialLoadStats()
  runTotal.value = plan.total
  controller = new AbortController()
  try {
    await runLoad(plan, props.gatewayContext, props.model.aiModelId, controller, stats.value)
  } finally {
    controller = null
  }
}

function stop() { controller?.abort() }
watch(() => [props.gatewayContext?.endpoint.baseUrl, props.gatewayContext?.apiKey.key, props.model.aiModelId],
  (next, previous) => { if (next.some((value, i) => value !== previous[i])) stop() })
onBeforeUnmount(stop)
const average = (sum: number) => stats.value.completed ? Math.round(sum / stats.value.completed).toLocaleString() : 'N/A'
const field = 'h-9 w-full min-w-0 rounded-md border border-input bg-background px-2 text-sm tabular-nums focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-60'
</script>

<template>
  <div class="grid min-w-0 gap-4 xl:grid-cols-2">
    <form class="min-w-0 space-y-4 rounded-lg border bg-card p-4 shadow-card" @submit.prevent="start">
      <div class="flex flex-wrap items-center justify-between gap-1">
        <h2 class="font-semibold">Request mix</h2>
        <span class="text-xs text-muted-foreground">Streaming chat completions</span>
      </div>
      <fieldset :disabled="busy" class="min-w-0 space-y-4">
        <div class="grid grid-cols-2 gap-3">
          <label class="space-y-1.5 text-xs font-medium">
            <span>Parallel requests</span>
            <input v-model.number="plan.parallel" type="number" required min="1" :max="MAX_PARALLEL" :class="field" />
          </label>
          <label class="space-y-1.5 text-xs font-medium">
            <span>Total requests</span>
            <input v-model.number="plan.total" type="number" required :min="plan.parallel" :max="MAX_REQUESTS" :class="field" />
          </label>
        </div>
        <div v-for="{ label, range } in ranges" :key="label" class="space-y-2 border-t pt-3">
          <h3 class="text-sm font-medium">{{ label }} <span class="font-normal text-muted-foreground">tokens</span></h3>
          <div class="grid grid-cols-2 gap-2 sm:grid-cols-[1.4fr_1fr_1fr]">
            <label class="col-span-2 min-w-0 space-y-1 text-xs text-muted-foreground sm:col-span-1">
              <span>Distribution</span>
              <select v-model="range.distribution" :aria-label="label + ' distribution'" :class="field" class="text-foreground">
                <option value="uniform">Uniform</option>
                <option value="log-uniform">Log-uniform</option>
              </select>
            </label>
            <label class="min-w-0 space-y-1 text-xs text-muted-foreground">
              <span>From</span>
              <input v-model.number="range.from" type="number" required min="1" :max="MAX_TOKENS_UPPER_BOUND"
                :aria-label="label + ' from'" :class="field" class="text-foreground" />
            </label>
            <label class="min-w-0 space-y-1 text-xs text-muted-foreground">
              <span>To</span>
              <input v-model.number="range.to" type="number" required min="1" :max="MAX_TOKENS_UPPER_BOUND"
                :aria-label="label + ' to'" :class="field" class="text-foreground" />
            </label>
          </div>
        </div>
        <div class="flex items-center gap-2">
          <Switch id="force-decode" v-model="plan.ignoreEos" :disabled="busy" />
          <label for="force-decode" class="text-sm">Request full decode length</label>
          <code class="text-xs text-muted-foreground">ignore_eos</code>
        </div>
      </fieldset>
      <p class="text-xs leading-relaxed text-muted-foreground">
        Two extra requests estimate prompt size for this model. Prefill lengths are approximate.
        Equal bounds give a fixed target. Engines can stop early without <code>ignore_eos</code>.
      </p>
      <p v-if="problem && !busy" role="status" class="text-xs text-muted-foreground">{{ problem }}</p>
      <div class="flex flex-wrap items-center justify-between gap-2">
        <RouterLink :to="{ name: RouteNames.Traffic }" target="_blank" rel="noopener"
          class="inline-flex items-center gap-1 text-sm hover:underline">
          Open Traffic <ArrowUpRight class="size-4" />
        </RouterLink>
        <Button v-if="busy" type="button" variant="outline" @click="stop">
          <Square class="size-3.5 fill-current" /> Stop
        </Button>
        <Button v-else type="submit" :disabled="!!problem" :title="problem ?? undefined">
          <Play class="size-4" /> Start load
        </Button>
      </div>
    </form>
    <section class="min-w-0 space-y-4 rounded-lg border bg-card p-4 shadow-card" aria-label="Load results">
      <div class="flex items-center justify-between">
        <h2 class="font-semibold">Run results</h2>
        <span role="status" class="flex items-center gap-1.5 text-xs">
          <Loader2 v-if="busy" class="size-3.5 animate-spin text-primary" />{{ stats.phase }}
        </span>
      </div>
      <div class="space-y-2 text-xs tabular-nums">
        <div class="flex justify-between">
          <span>{{ stats.completed }} / {{ runTotal || plan.total }} completed</span>
          <span>{{ (stats.elapsedMs / 1000).toFixed(1) }} s</span>
        </div>
        <div class="h-1.5 overflow-hidden rounded-full bg-muted">
          <div class="h-full bg-primary transition-[width]" :style="{ width: (runTotal ? 100 * stats.completed / runTotal : 0) + '%' }" />
        </div>
        <div class="flex flex-wrap gap-x-4 gap-y-1 text-muted-foreground">
          <span>{{ stats.inFlight }} in flight</span>
          <span>{{ stats.failed }} failed</span>
          <span>{{ stats.cancelled }} cancelled</span>
        </div>
      </div>
      <div class="grid grid-cols-2 gap-3 border-y py-3 text-xs text-muted-foreground">
        <div v-for="item in [{ name: 'prefill', total: stats.input }, { name: 'decode', total: stats.output }]" :key="item.name">
          Mean {{ item.name }} tokens
          <div class="mt-1 text-xl font-semibold tabular-nums text-foreground">{{ average(item.total) }}</div>
        </div>
      </div>
      <PlaygroundErrorMessage v-if="stats.error" :message="stats.error" />
      <div class="space-y-1">
        <h3 class="text-sm font-medium">Recent requests</h3>
        <p class="text-xs text-muted-foreground">Last 8 completions in this run · Target → reported tokens</p>
        <div class="overflow-x-auto">
          <table class="w-full whitespace-nowrap text-right text-xs tabular-nums">
            <thead class="text-muted-foreground">
              <tr><th class="py-2 text-left">#</th><th>Prefill</th><th>Decode</th><th>Time</th></tr>
            </thead>
            <tbody>
              <tr v-for="row in stats.recent" :key="row.number" class="border-t">
                <td class="py-2 text-left text-muted-foreground">{{ row.number }}</td>
                <td>{{ row.prefill }} → {{ row.input }}</td>
                <td>{{ row.decode }} → {{ row.output }}</td>
                <td>{{ (row.elapsedMs / 1000).toFixed(2) }} s</td>
              </tr>
              <tr v-if="!stats.recent.length"><td colspan="4" class="border-t py-6 text-center text-muted-foreground">No completed requests yet.</td></tr>
            </tbody>
          </table>
        </div>
      </div>
    </section>
  </div>
</template>
