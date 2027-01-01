<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useDevicePixelRatio, useElementSize } from '@vueuse/core'
import { useTheme } from '@/composables/useTheme'
import { clock, focusedSeries, inFocus, pack, type DeploymentFocus, type LaneItem, type TokenExperience } from './measurements'
import { BAR_HEIGHT, BAR_TOP, ROW_HEIGHT, drawTimeline, requestAt, timelineAxis, timelineColors } from './request-timeline'
import RequestDetails from './RequestDetails.vue'

const props = defineProps<{ data: TokenExperience; focus?: DeploymentFocus | null }>()
const summary = computed(() => focusedSeries(props.data, props.focus))
const host = ref<HTMLElement>()
const canvas = ref<HTMLCanvasElement>()
const { width, height: viewport } = useElementSize(host)
const { pixelRatio } = useDevicePixelRatio()
const { isDark } = useTheme()
const colors = computed(() => timelineColors(isDark.value))
const now = computed(() => Date.parse(props.data.as_of))
const from = computed(() => now.value - props.data.summary_seconds * 1000)
const layout = computed<ReturnType<typeof pack>>(previous =>
  pack(props.data.requests, from.value, now.value, previous?.laneById),
)
const height = computed(() => Math.max(96, layout.value.lanes * ROW_HEIGHT + 4))
const axis = computed(() => timelineAxis(width.value, from.value, now.value))
const active = shallowRef<LaneItem | null>(null)
let pointerSelection = false
watch(layout, next => {
  const id = active.value?.row.request_id
  if (id) active.value = next.items.find(item => item.row.request_id === id) ?? null
})
// Moving between full-contrast requests only moves the HTML outline and tooltip.
const highlight = computed(() => active.value && !inFocus(active.value.row, props.focus) ? active.value : null)
const phases = [
  { tone: 'waiting', label: 'First token wait' },
  { tone: 'generating', label: 'Generating' },
  { tone: 'unmeasured', label: 'Timing unavailable' },
  { tone: 'unanswered', label: 'No answer' },
] as const

// The spacer preserves the scroll range. The bitmap only covers the visible
// rows and a small margin so short scrolls need no new frame.
const margin = 4 * ROW_HEIGHT
let top = 0
let bottom = 0
let frame: number | null = null
function paint() {
  frame = null
  const el = canvas.value
  if (!el || !host.value || !width.value || !viewport.value) return
  const ctx = el.getContext('2d')
  if (!ctx) return
  const scroll = Math.max(0, Math.min(host.value.scrollTop, height.value - viewport.value))
  top = Math.max(0, Math.floor(scroll) - margin)
  bottom = Math.min(height.value, Math.ceil(scroll + viewport.value) + margin)
  const ratio = pixelRatio.value
  const w = Math.round(width.value * ratio)
  const h = Math.round((bottom - top) * ratio)
  if (el.width !== w) el.width = w
  if (el.height !== h) el.height = h
  el.style.top = top + 'px'
  el.style.height = bottom - top + 'px'
  ctx.setTransform(ratio, 0, 0, ratio, 0, -top * ratio)
  drawTimeline(ctx, layout.value.byLane, axis.value, colors.value, {
    top, bottom, focus: props.focus, highlight: highlight.value,
  })
}
function queuePaint() {
  if (frame === null) frame = requestAnimationFrame(paint)
}
function trackScroll() {
  const y = host.value?.scrollTop ?? 0
  if (pointerSelection) active.value = null
  if ((top > 0 && y < top + margin / 2) ||
      (bottom < height.value && y + viewport.value > bottom - margin / 2)) queuePaint()
}
watch([layout, axis, viewport, pixelRatio, colors, () => props.focus, highlight], queuePaint, { flush: 'post' })
onBeforeUnmount(() => {
  if (frame !== null) cancelAnimationFrame(frame)
})

function point(event: MouseEvent) {
  const el = host.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  pointerSelection = true
  active.value = requestAt(layout.value.byLane, axis.value, event.clientX - rect.left, event.clientY - rect.top + el.scrollTop)
}
function move(direction: number) {
  pointerSelection = false
  const all = layout.value.items
  const index = active.value ? all.indexOf(active.value) : all.length
  const next = all[Math.max(0, Math.min(all.length - 1, index + direction))]
  active.value = next ?? null
  if (next && host.value && viewport.value) {
    const start = next.lane * ROW_HEIGHT + BAR_TOP
    const scroll = host.value.scrollTop
    if (start < scroll || start + BAR_HEIGHT > scroll + viewport.value) {
      host.value.scrollTop = start + BAR_HEIGHT / 2 - viewport.value / 2
    }
  }
}
</script>

<template>
  <section class="rounded-lg border bg-card shadow-card">
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 pt-4">
      <h2 class="font-semibold">Request Concurrency</h2>
      <div class="flex flex-wrap gap-x-3 text-xs tabular-nums">
        <span><template v-if="focus">{{ summary?.request_count ?? 0 }} of </template>{{ data.requests.length }} requests · {{ data.summary_seconds / 60 }} min</span>
        <span>{{ layout.lanes }} lanes in view</span>
        <span>{{ summary?.running_requests ?? 0 }} running</span>
        <span>{{ summary?.failed_requests ?? 0 }} failed</span>
        <span>{{ summary?.aborted_requests ?? 0 }} aborted</span>
      </div>
    </div>
    <div class="flex flex-wrap gap-x-4 gap-y-1 px-4 py-3 text-xs text-foreground/80">
      <span v-for="phase in phases" :key="phase.tone" class="flex items-center gap-1.5">
        <i :style="{ backgroundColor: colors[phase.tone] }" class="h-2.5 w-3 rounded-sm" />{{ phase.label }}
      </span>
      <span>Stronger contrast shows more output events</span>
      <span class="ml-auto">UTC</span>
    </div>
    <div class="relative mx-4 mb-3">
      <div class="relative h-[22px] font-mono text-[10px] opacity-80" aria-hidden="true">
        <span v-for="(tick, i) in axis.ticks" :key="i" class="absolute"
          :class="i === 0 ? '' : i === axis.ticks.length - 1 ? '-translate-x-full' : '-translate-x-1/2'"
          :style="{ left: axis.x(tick) + 'px' }">
          {{ clock(tick) }}
        </span>
      </div>
      <div ref="host" tabindex="0" role="group" aria-label="Requests by time. Use left and right arrows to inspect."
        class="max-h-96 overflow-y-auto rounded focus-visible:outline-2"
        @keydown.left.prevent="move(-1)" @keydown.right.prevent="move(1)" @keydown.esc="active = null"
        @pointermove="point" @click="point" @scroll.passive="trackScroll" @pointerleave="active = null" @blur="active = null">
        <div class="relative overflow-hidden" :style="{ height: height + 'px' }" aria-hidden="true">
          <canvas ref="canvas" class="absolute left-0 w-full font-mono" />
          <div v-if="active" class="pointer-events-none absolute outline outline-1" :style="{
            left: axis.x(active.start) + 'px', top: active.lane * ROW_HEIGHT + BAR_TOP + 'px',
            width: Math.max(2, axis.x(active.end) - axis.x(active.start)) + 'px', height: BAR_HEIGHT + 'px',
          }" />
          <div v-if="!layout.items.length" class="absolute inset-0 grid place-items-center text-xs">No requests in this interval</div>
        </div>
      </div>
      <div aria-live="polite">
        <RequestDetails v-if="active" :row="active.row" :now="now" class="bottom-3"
          :class="(active.start + active.end) / 2 < (from + now) / 2 ? 'right-0' : 'left-0'" />
      </div>
    </div>
  </section>
</template>
