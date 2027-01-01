<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useElementSize } from '@vueuse/core'
import { ChevronLeft, ChevronRight, Minus, Plus, RotateCcw } from 'lucide-vue-next'
import { clock, pack, type LaneItem, type TokenExperience } from './measurements'
import RequestDetails from './RequestDetails.vue'

const props = defineProps<{ data: TokenExperience }>()
const host = ref<HTMLElement>()
const { width, height: viewport } = useElementSize(host)
const now = computed(() => Date.parse(props.data.as_of))
const span = ref(300000)
const offset = ref(0)
const to = computed(() => now.value - offset.value)
const from = computed(() => to.value - span.value)
const layout = computed(() => pack(props.data.requests, from.value, to.value, now.value))
const left = 36
const rowHeight = 16
// Reserve equal space either side of the first lane even with an even lane
// count or when a single request occupies the minimum-height chart.
const height = computed(() => Math.max(96, (layout.value.middle * 2 + 1) * rowHeight + 4))
const laneCenter = (lane: number) => height.value / 2 + (lane - layout.value.middle) * rowHeight
const plot = computed(() => Math.max(1, width.value - left - 12))
const x = (at: number) => left + plot.value * Math.min(1, Math.max(0, (at - from.value) / span.value))
const ticks = computed(() => {
  const count = Math.max(2, Math.min(10, Math.floor(plot.value / 88)))
  return Array.from({ length: count + 1 }, (_, i) => from.value + i / count * span.value)
})
const selected = ref<string | null>(null)
const active = computed(() => layout.value.items.find(item => item.row.request_id === selected.value))

function pan(delta: number) {
  offset.value = Math.max(0, Math.min(300000 - span.value, offset.value + delta))
}
function zoom(factor: number, anchor = 1) {
  const before = span.value
  span.value = Math.max(5000, Math.min(300000, before * factor))
  pan((before - span.value) * (1 - anchor))
}
function wheel(event: WheelEvent) {
  if (!event.ctrlKey && !event.metaKey) return
  event.preventDefault()
  const mouse = event.clientX - host.value!.getBoundingClientRect().left
  zoom(event.deltaY > 0 ? 1.25 : 0.8, Math.max(0, Math.min(1, (mouse - left) / plot.value)))
}
function leave(event: PointerEvent) {
  if (event.pointerType === 'mouse') selected.value = null
}
function move(direction: number) {
  const all = layout.value.items
  const index = active.value ? all.indexOf(active.value) : all.length
  const next = all[Math.max(0, Math.min(all.length - 1, index + direction))]
  selected.value = next?.row.request_id ?? null
  if (next && host.value) {
    const y = laneCenter(next.lane)
    if (y - rowHeight / 2 < scrollTop.value || y + rowHeight / 2 > scrollTop.value + viewport.value) {
      host.value.scrollTop = y - viewport.value / 2
    }
  }
}

const phases = [
  { tone: 'waiting', label: 'First token wait' },
  { tone: 'generating', label: 'Generating' },
  { tone: 'unmeasured', label: 'Timing unavailable' },
  { tone: 'unanswered', label: 'No answer' },
]
function segments({ row, start, end, first }: LaneItem) {
  const bars: { x: number; width: number; tone: string; opacity: number }[] = []
  function add(a: number, b: number, tone: string, opacity = 1) {
    if (a > to.value || b < from.value || b < a) return
    bars.push({ x: x(a), width: Math.max(1.5, x(b) - x(a)), tone, opacity })
  }
  if (first === null) {
    const unknown = row.outcome === 'served' && row.output_tokens !== 0
    const tone = row.outcome === 'running' ? 'waiting' : unknown ? 'unmeasured' : 'unanswered'
    add(start, end, tone)
    return bars
  }
  if (first > start) add(start, first, 'waiting')
  let cursor = first
  for (const [observed, count] of row.progress) {
    if (observed <= cursor) continue
    const until = Math.min(end, observed)
    const rate = count * 1000 / Math.max(200, until - cursor)
    add(cursor, until, 'generating', 0.32 + 0.68 * Math.min(1, rate / 40))
    cursor = until
    if (cursor >= end) break
  }
  if (cursor < end || first === end) add(cursor, end, 'generating', .55)
  return bars
}
// Draw only visible lanes and a small margin. Keep the whole layout for
// keyboard navigation, even when thousands of requests overlap.
const scrollTop = ref(0)
function trackScroll() {
  scrollTop.value = host.value?.scrollTop ?? 0
}
// Start at the middle of a long chart. Preserve a user's distance from that
// point when new observations change the peak concurrency.
let previousOverflow = 0
watch([height, viewport], () => {
  const el = host.value
  if (!el) return
  // Read both dimensions together. ResizeObserver can still have the old
  // viewport height when the chart first crosses the scrolling threshold.
  const overflow = el.scrollHeight - el.clientHeight
  if (overflow === previousOverflow) return
  el.scrollTop = scrollTop.value + (overflow - previousOverflow) / 2
  previousOverflow = overflow
  trackScroll()
}, { flush: 'post' })
const laneOffset = computed(() => scrollTop.value - (laneCenter(0) - rowHeight / 2))
const firstLane = computed(() => Math.max(0, Math.floor(laneOffset.value / rowHeight) - 3))
const afterLane = computed(() => Math.min(layout.value.lanes,
  Math.ceil((laneOffset.value + viewport.value) / rowHeight) + 3))
const visibleLanes = computed(() => Array.from(
  { length: Math.max(0, afterLane.value - firstLane.value) }, (_, i) => firstLane.value + i + 1,
))
const bars = computed(() => layout.value.items
  .filter(item => item.lane >= firstLane.value && item.lane < afterLane.value)
  .map(item => ({ ...item, parts: segments(item) })))
</script>

<template>
  <section class="rounded-lg border bg-card shadow-card">
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 pt-4">
      <h2 class="font-semibold">Concurrent requests</h2>
      <div class="flex flex-wrap gap-x-3 text-xs tabular-nums">
        <span>{{ data.requests.length }} requests · 5 min</span>
        <span>{{ layout.lanes }} lanes in view</span>
        <span>{{ data.running_requests }} running</span>
        <span>{{ data.failed_requests }} failed</span>
        <span>{{ data.aborted_requests }} aborted</span>
      </div>
      <div class="control-group ml-auto text-xs" aria-label="Timeline zoom and position" role="group">
        <button class="control-group-item" aria-label="Earlier" title="Earlier" :disabled="offset + span >= 300000" @click="pan(span / 2)"><ChevronLeft /></button>
        <button class="control-group-item" aria-label="Zoom out" title="Zoom out" :disabled="span >= 300000" @click="zoom(2)"><Minus /></button>
        <button class="control-group-item reset gap-1 font-mono" title="Show all five minutes" aria-label="Reset timeline" @click="zoom(60)">
          <RotateCcw />{{ span % 60000 === 0 ? span / 60000 + 'm' : Math.round(span / 1000) + 's' }}
        </button>
        <button class="control-group-item" aria-label="Zoom in" title="Zoom in" :disabled="span <= 5000" @click="zoom(.5)"><Plus /></button>
        <button class="control-group-item" aria-label="Later" title="Later" :disabled="offset <= 0" @click="pan(-span / 2)"><ChevronRight /></button>
      </div>
    </div>
    <div class="flex flex-wrap gap-x-4 gap-y-1 px-4 py-3 text-xs text-foreground/80">
      <span v-for="phase in phases" :key="phase.tone" class="flex items-center gap-1.5">
        <i :class="phase.tone" class="h-2.5 w-3 rounded-sm bg-current" />{{ phase.label }}
      </span>
      <span>Stronger contrast shows more output events</span>
      <span class="ml-auto">UTC</span>
    </div>
    <div class="relative mx-4 mb-3">
      <svg width="100%" height="22" class="font-mono text-[10px] opacity-80" aria-hidden="true">
        <text v-for="(tick, index) in ticks" :key="index" :x="x(tick)" y="13" fill="currentColor"
          :text-anchor="index === 0 ? 'start' : index === ticks.length - 1 ? 'end' : 'middle'">{{ clock(tick) }}</text>
      </svg>
      <div ref="host" tabindex="0" role="group" aria-label="Requests by time. Use left and right arrows to inspect."
        class="max-h-96 overflow-y-auto rounded focus-visible:outline-2"
        @keydown.left.prevent="move(-1)" @keydown.right.prevent="move(1)" @keydown.esc="selected = null"
        @scroll.passive="trackScroll" @wheel="wheel" @pointerleave="selected = null" @blur="selected = null">
        <svg width="100%" :height="height" class="block font-mono text-[10px]" aria-hidden="true">
          <rect :x="left" :width="plot" :height="height" fill="var(--muted)" rx="3" />
          <line v-for="(tick, i) in ticks" :key="i" :x1="x(tick)" :x2="x(tick)" :y2="height" stroke="currentColor" opacity=".12" />
          <g v-for="n in visibleLanes" :key="n">
            <text x="25" :y="laneCenter(n - 1) + 3" text-anchor="end" fill="currentColor" opacity=".7">{{ n }}</text>
            <line :x1="left" :x2="left + plot" :y1="laneCenter(n - 1) + rowHeight / 2" :y2="laneCenter(n - 1) + rowHeight / 2" stroke="var(--card)" />
          </g>
          <g v-for="bar in bars" :key="bar.row.request_id" :transform="`translate(0,${laneCenter(bar.lane) - 6})`"
            @pointerenter="selected = bar.row.request_id" @click="selected = bar.row.request_id"
            @pointerleave="leave">
            <rect v-for="(part, i) in bar.parts" :key="i" :class="part.tone" fill="currentColor"
              :opacity="part.opacity" :x="part.x" :width="part.width" height="12" />
            <rect :x="x(bar.start)" :width="Math.max(2, x(bar.end) - x(bar.start))" height="12"
              fill="transparent" :stroke="selected === bar.row.request_id ? 'currentColor' : 'none'" />
            <path v-if="bar.end <= to && ['failed','aborted'].includes(bar.row.outcome)" class="unanswered"
              stroke="currentColor" stroke-width="2" :d="`M${x(bar.end)} 0v12`" />
          </g>
          <text v-if="!layout.items.length" x="50%" y="54" text-anchor="middle" class="fill-current font-sans text-xs">No requests in this interval</text>
        </svg>
      </div>
      <div aria-live="polite">
        <RequestDetails v-if="active" :row="active.row" :now="now" class="bottom-3"
          :class="(active.start + active.end) / 2 < (from + to) / 2 ? 'right-0' : 'left-0'" />
      </div>
    </div>
  </section>
</template>

<style scoped>
.control-group-item { display: inline-flex; align-items: center; justify-content: center; min-width: 2rem; }
.control-group-item.reset { min-width: 4.5rem; }
.control-group-item:disabled { opacity: .45; cursor: default; }
.control-group-item svg { width: 14px; height: 14px; }
.waiting { color: #dda215; }
.generating { color: #7947d5; }
.unanswered { color: #de3978; }
.unmeasured { color: #728ba3; }
:global(.dark .experience .waiting) { color: #ffd23f; }
:global(.dark .experience .unanswered) { color: #ff5fa2; }
:global(.dark .experience .unmeasured) { color: #8fa6bd; }
</style>
