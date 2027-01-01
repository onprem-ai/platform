<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useDevicePixelRatio, useElementSize } from '@vueuse/core'
import { useTheme } from '@/composables/useTheme'
import { inFocus, scales, type DeploymentFocus, type ExperienceSeries, type Metric } from './measurements'
import {
  drawScatter, pointAt, scatterLayout, SCATTER_HEIGHT, type ScatterPoint, type ScatterWindow,
} from './experience-scatter'
import RequestDetails from './RequestDetails.vue'

const props = defineProps<{
  metric: Metric
  window: ScatterWindow
  medians?: ExperienceSeries['medians']
  focus?: DeploymentFocus | null
}>()
const host = ref<HTMLElement>()
const canvas = ref<HTMLCanvasElement>()
const { width } = useElementSize(host)
const { pixelRatio } = useDevicePixelRatio()
const { isDark } = useTheme()
const minutes = computed(() => props.window.seconds / 60)
const layout = computed(() => scatterLayout(props.window, props.metric, width.value))
const label = computed(() => {
  const count = props.window.samples.length
  return `${scales[props.metric].heading}, ${count} ${count === 1 ? 'call' : 'calls'} in ${minutes.value} minutes. Use left and right arrows to inspect.`
})
const active = shallowRef<ScatterPoint | null>(null)
watch(layout, next => {
  const id = active.value?.row.request_id
  if (id) active.value = next.points.find(p => p.row.request_id === id) ?? null
})

let frame: number | null = null
function paint() {
  frame = null
  const el = canvas.value
  if (!el || !width.value) return
  const ctx = el.getContext('2d')
  if (!ctx) return
  const w = Math.round(width.value * pixelRatio.value)
  const h = Math.round(SCATTER_HEIGHT * pixelRatio.value)
  if (el.width !== w) el.width = w
  if (el.height !== h) el.height = h
  ctx.setTransform(w / width.value, 0, 0, h / SCATTER_HEIGHT, 0, 0)
  drawScatter(ctx, layout.value, props.medians, props.focus)
}
watch([layout, pixelRatio, isDark, () => props.focus, () => props.medians], () => {
  if (frame === null) frame = requestAnimationFrame(paint)
}, { flush: 'post' })
onBeforeUnmount(() => {
  if (frame !== null) cancelAnimationFrame(frame)
})

// The outline and tooltip move independently of the plotted requests.
function point(event: MouseEvent) {
  const rect = canvas.value?.getBoundingClientRect()
  if (!rect) return
  active.value = pointAt(layout.value.points, event.clientX - rect.left, event.clientY - rect.top, props.focus)
}
function move(step: number) {
  const all = layout.value.points
  const current = active.value ? all.indexOf(active.value) : all.length
  active.value = all[Math.max(0, Math.min(all.length - 1, current + step))] ?? null
}
</script>

<template>
  <div ref="host" class="relative min-w-0 self-center focus-visible:outline-2" role="group" tabindex="0" :aria-label="label"
    @keydown.left.prevent="move(-1)" @keydown.right.prevent="move(1)" @keydown.esc="active = null"
    @blur="active = null" @pointermove="point" @click="point" @pointerleave="active = null">
    <canvas ref="canvas" aria-hidden="true" class="block w-full" :style="{ height: SCATTER_HEIGHT + 'px' }" />
    <div aria-hidden="true" class="pointer-events-none absolute inset-0 font-mono text-[10px]">
      <template v-for="band in layout.bands" :key="band.from">
        <span v-if="width > 500 && band.height > 11" class="absolute -translate-y-1/2 whitespace-nowrap font-sans text-[11px] font-medium"
          :class="band.tone" :style="{ left: layout.right + 14 + 'px', top: band.y + band.height / 2 + 'px' }">
          {{ band.label }}
        </span>
      </template>
      <span v-for="tick in layout.ticks" :key="tick.value" class="absolute -translate-y-1/2 text-right opacity-80"
        :style="{ width: layout.left - 7 + 'px', top: tick.y + 'px' }">{{ tick.value }}</span>
      <span v-for="time in layout.times" :key="time.minutes" class="absolute bottom-0.5 -translate-x-1/2 opacity-80"
        :style="{ left: time.x + 'px' }">{{ time.minutes ? '−' + time.minutes + 'm' : 'now' }}</span>
      <span v-if="!layout.points.length" class="absolute top-1/2 -translate-x-1/2 -translate-y-1/2 whitespace-nowrap font-sans text-xs"
        :style="{ left: (layout.left + layout.right) / 2 + 'px' }">No measured calls in {{ minutes }} minutes</span>
      <span v-if="active" class="absolute rounded-full outline-2 outline-offset-1 outline-current" :style="{
        left: active.x - active.radius + 'px', top: active.y - active.radius + 'px',
        width: active.radius * 2 + 'px', height: active.radius * 2 + 'px',
      }">
        <span v-if="!inFocus(active.row, focus)" class="block size-full rounded-full bg-current opacity-75" :class="active.tone" />
      </span>
    </div>
    <div aria-live="polite">
      <RequestDetails v-if="active" class="top-2" :row="active.row" :now="props.window.now"
        :class="active.x > width / 2 ? 'left-0' : 'right-0'" />
    </div>
  </div>
</template>
