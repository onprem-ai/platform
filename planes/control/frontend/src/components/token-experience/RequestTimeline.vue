<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useDevicePixelRatio, useElementSize, useEventListener } from '@vueuse/core'
import { X } from 'lucide-vue-next'
import { DialogClose } from 'reka-ui'
import InfoHint from '@/components/InfoHint.vue'
import { useTheme } from '@/composables/useTheme'
import { clock, focusedSeries, inFocus, pack, type DeploymentFocus, type LaneItem, type TokenExperience } from './measurements'
import { drawTimeline, requestAt, timelineAxis, timelineColors } from './request-timeline'
import RequestDetails from './RequestDetails.vue'

const props = defineProps<{ data: TokenExperience; focus?: DeploymentFocus | null }>()
const summary = computed(() => focusedSeries(props.data, props.focus))
const host = ref<HTMLElement>()
const canvas = ref<HTMLCanvasElement>()
const outline = ref<HTMLElement>()
const { width } = useElementSize(host)
const { pixelRatio } = useDevicePixelRatio()
const { isDark } = useTheme()
const colors = computed(() => timelineColors(isDark.value))
const now = computed(() => Date.parse(props.data.as_of))
const from = computed(() => now.value - props.data.summary_seconds * 1000)
const layout = computed<ReturnType<typeof pack>>(previous =>
  pack(props.data.requests, from.value, now.value, previous?.laneById),
)
const axis = computed(() => timelineAxis(width.value, from.value, now.value, layout.value.lanes))
const active = shallowRef<LaneItem | null>(null)
const selectedBar = computed(() => active.value ? axis.value.bar(active.value.lane) : null)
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

// Very tall timelines use the page viewport plus a margin. A 5,000-lane
// window must not allocate a 15,000 px bitmap at full device resolution.
const margin = 256
let top = 0
let bottom = 0
let frame: number | null = null
function paint() {
  frame = null
  const el = canvas.value
  if (!el || !host.value || !width.value) return
  const ctx = el.getContext('2d')
  if (!ctx) return
  const offset = -host.value.getBoundingClientRect().top
  top = Math.max(0, Math.floor(offset) - margin)
  bottom = Math.min(axis.value.height, Math.ceil(offset + window.innerHeight) + margin)
  if (bottom <= top) return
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
useEventListener('scroll', () => {
  if (pointerSelection) active.value = null
  if (!host.value || (top === 0 && bottom === axis.value.height)) return
  const offset = -host.value.getBoundingClientRect().top
  if (offset > axis.value.height || offset + window.innerHeight < 0) return
  if ((top > 0 && offset < top + margin / 2) ||
      (bottom < axis.value.height && offset + window.innerHeight > bottom - margin / 2)) queuePaint()
}, { passive: true })
useEventListener('resize', queuePaint)
watch([layout, axis, pixelRatio, colors, () => props.focus, highlight], queuePaint, { flush: 'post' })
onBeforeUnmount(() => {
  if (frame !== null) cancelAnimationFrame(frame)
})

function point(event: MouseEvent) {
  const el = host.value
  if (!el) return
  const rect = el.getBoundingClientRect()
  pointerSelection = true
  active.value = requestAt(layout.value.byLane, axis.value, event.clientX - rect.left, event.clientY - rect.top)
}
async function move(direction: number) {
  pointerSelection = false
  const all = layout.value.items
  const index = active.value ? all.indexOf(active.value) : all.length
  const next = all[Math.max(0, Math.min(all.length - 1, index + direction))]
  active.value = next ?? null
  await nextTick()
  const rect = outline.value?.getBoundingClientRect()
  if (rect && (rect.top < 0 || rect.bottom > window.innerHeight)) {
    outline.value?.scrollIntoView({ block: 'center', inline: 'nearest' })
  }
}
</script>

<template>
  <section class="rounded-lg border bg-card shadow-card">
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 pt-4 pb-3">
      <div class="flex items-center gap-1">
        <h2 class="font-semibold">Request Concurrency</h2>
        <InfoHint title="Request legend" text="Colors and contrast in the request timeline."
          label="Show Request Concurrency legend" class="size-7 items-center justify-center rounded">
          <DialogClose aria-label="Close legend"
            class="absolute right-4 top-5 inline-flex size-8 items-center justify-center rounded text-muted-foreground hover:text-foreground">
            <X class="size-4" />
          </DialogClose>
          <ul class="grid gap-3 sm:grid-cols-2">
            <li v-for="phase in phases" :key="phase.tone" class="flex items-center gap-2">
              <i aria-hidden="true" :style="{ backgroundColor: colors[phase.tone] }" class="h-3 w-5 rounded-sm" />
              {{ phase.label }}
            </li>
          </ul>
          <p class="mt-4 flex items-center gap-3 border-t pt-4">
            <span aria-hidden="true" class="flex shrink-0 overflow-hidden rounded-sm">
              <i v-for="opacity in [0.32, 0.55, 0.78, 1]" :key="opacity"
                class="size-3" :style="{ backgroundColor: colors.generating, opacity }" />
            </span>
            Stronger contrast shows more output events
          </p>
        </InfoHint>
      </div>
      <div class="flex flex-wrap gap-x-3 text-xs tabular-nums">
        <span><template v-if="focus">{{ summary?.request_count ?? 0 }} of </template>{{ data.requests.length }} requests · {{ data.summary_seconds / 60 }} min</span>
        <span>{{ layout.lanes }} lanes in view</span>
        <span>{{ summary?.running_requests ?? 0 }} running</span>
        <span>{{ summary?.failed_requests ?? 0 }} failed</span>
        <span>{{ summary?.aborted_requests ?? 0 }} aborted</span>
      </div>
    </div>
    <div class="relative mx-4 mb-3">
      <div class="relative h-[22px] font-mono text-[10px] opacity-80" aria-hidden="true">
        <span class="absolute left-0 w-[25px] text-right">UTC</span>
        <span v-for="(tick, i) in axis.ticks" :key="i" class="absolute"
          :class="i === 0 ? '' : i === axis.ticks.length - 1 ? '-translate-x-full' : '-translate-x-1/2'"
          :style="{ left: axis.x(tick) + 'px' }">
          {{ clock(tick) }}
        </span>
      </div>
      <div ref="host" tabindex="0" role="group" aria-label="Requests by time. Use left and right arrows to inspect."
        class="relative overflow-clip rounded focus-visible:outline-2" :style="{ height: axis.height + 'px' }"
        @keydown.left.prevent="move(-1)" @keydown.right.prevent="move(1)" @keydown.esc="active = null"
        @pointermove="point" @click="point" @pointerleave="active = null" @blur="active = null">
        <div aria-hidden="true">
          <canvas ref="canvas" class="absolute left-0 w-full font-mono" />
          <div v-if="active && selectedBar" ref="outline" class="pointer-events-none absolute outline outline-1" :style="{
            left: axis.x(active.start) + 'px', top: selectedBar.top + 'px',
            width: Math.max(2, axis.x(active.end) - axis.x(active.start)) + 'px', height: selectedBar.height + 'px',
          }" />
          <div v-if="!layout.items.length" class="absolute inset-0 grid place-items-center text-xs">No requests in this interval</div>
        </div>
      </div>
      <div aria-live="polite">
        <RequestDetails v-if="active && selectedBar" :row="active.row" :now="now"
          :style="{ bottom: Math.max(12, axis.height - selectedBar.top - 100) + 'px' }"
          :class="(active.start + active.end) / 2 < (from + now) / 2 ? 'right-0' : 'left-0'" />
      </div>
    </div>
  </section>
</template>
