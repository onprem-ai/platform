<script setup lang="ts">
import { computed } from 'vue'
import { Sparkline } from '@/components/ui/sparkline'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuCheckboxItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { BarChart3 } from 'lucide-vue-next'
import LiveChartWindowPicker from '@/components/LiveChartWindowPicker.vue'
import type { ModelChartDescriptor, ModelChartMetric } from '@/utils/apiGatewayCharts'

const props = defineProps<{
  chart: ModelChartDescriptor
  /** The page's chart windows: every model chart offers the same choice, and picking
   * one changes them all (the window lives in the page's URL). */
  windowMinutesChoices: number[] | null
  windowUnavailableReason: string
}>()

const emit = defineEmits<{
  (e: 'select-metric', seriesKey: string, metric: ModelChartMetric): void
  (e: 'select-window', windowMinutes: number): void
}>()

// Display config per metric -- same units the cluster-wide gateway charts
// used before they became per-model.
const METRIC_DISPLAY: Record<ModelChartMetric, { label: string; menuLabel: string; unit: string }> = {
  tokens: { label: 'Tokens', menuLabel: 'Tokens / s', unit: ' t/s' },
  requests: { label: 'Requests', menuLabel: 'Requests / m', unit: ' r/m' },
  dataRate: { label: 'Data Rate', menuLabel: 'Bytes / s', unit: ' B/s' },
}

const display = computed(() => METRIC_DISPLAY[props.chart.metric])
const chartLabel = computed(() => `${display.value.label} (${props.chart.windowMinutes} min)`)
</script>

<template>
  <div class="pt-1">
    <Sparkline
      :data="chart.points"
      :x-domain="chart.xDomain"
      :data-step="chart.bucketSeconds"
      :height="48"
      :square-corners="true"
      variant="bar"
      color="var(--foreground)"
      :label="chartLabel"
      :unit="display.unit"
      :show-area="true"
      :y-min-ceiling="1"
    >
      <template #actions>
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              class="text-muted-foreground hover:text-foreground transition-colors"
              title="Chart unit and time window"
              :data-testid="`model-chart-menu-${chart.seriesKey}`"
            >
              <BarChart3 class="h-3 w-3" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="w-36">
            <DropdownMenuLabel class="text-xs font-normal text-muted-foreground">Unit</DropdownMenuLabel>
            <DropdownMenuCheckboxItem
              v-for="metricOption in chart.availableMetrics"
              :key="metricOption"
              :model-value="metricOption === chart.metric"
              @update:model-value="emit('select-metric', chart.seriesKey, metricOption)"
            >
              {{ METRIC_DISPLAY[metricOption].menuLabel }}
            </DropdownMenuCheckboxItem>
            <DropdownMenuSeparator />
            <LiveChartWindowPicker
              embedded
              :window-minutes="chart.windowMinutes"
              :window-minutes-choices="windowMinutesChoices"
              :unavailable-reason="windowUnavailableReason"
              :test-id="`model-chart-window-${chart.seriesKey}`"
              @select="(minutes: number) => emit('select-window', minutes)"
            />
          </DropdownMenuContent>
        </DropdownMenu>
      </template>
    </Sparkline>
  </div>
</template>
