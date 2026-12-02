<template>
  <div class="relative w-full">
    <div class="relative h-8 px-3" ref="trackRef" @click="handleTrackClick">
      <!-- Track container (accounts for thumb radius) -->
      <div class="absolute top-3 left-3 right-3 h-2">
        <!-- Background track -->
        <div class="absolute inset-0 bg-secondary rounded-lg"></div>

        <!-- Active range -->
        <div
          class="absolute top-0 bottom-0 bg-primary rounded-lg"
          :style="{
            left: `${getLeftPercent()}%`,
            width: `${getWidthPercent()}%`
          }"
        ></div>
      </div>
      
      <!-- Min thumb -->
      <div
        class="absolute top-1 w-6 h-6 bg-foreground rounded-full border-2 border-background shadow-sm cursor-pointer hover:scale-110 transition-transform z-30"
        :style="{ left: `calc(${getLeftPercent()}% - 12px)` }"
        @mousedown.prevent="startDrag('min', $event)"
      ></div>
      
      <!-- Max thumb -->
      <div
        class="absolute top-1 w-6 h-6 bg-foreground rounded-full border-2 border-background shadow-sm cursor-pointer hover:scale-110 transition-transform z-30"
        :style="{ left: `calc(${getRightPercent()}% - 12px)` }"
        @mousedown.prevent="startDrag('max', $event)"
      ></div>
    </div>
    
    <!-- Labels -->
    <div class="flex justify-between text-xs text-muted-foreground mt-2 px-3">
      <span>{{ formatLabel(modelValue[0]) }}</span>
      <span>{{ formatLabel(modelValue[1]) }}</span>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, onUnmounted } from 'vue'

interface Props {
  modelValue: [number, number]
  min?: number
  max?: number
  step?: number
  formatLabel?: (value: number) => string
}

const props = withDefaults(defineProps<Props>(), {
  min: 0,
  max: 100,
  step: 1,
  formatLabel: (v: number) => v.toString()
})

const emit = defineEmits<{
  'update:modelValue': [value: [number, number]]
}>()

const trackRef = ref<HTMLElement | null>(null)
const dragging = ref<'min' | 'max' | null>(null)

const getLeftPercent = (): number => {
  return ((props.modelValue[0] - props.min) / (props.max - props.min)) * 100
}

const getRightPercent = (): number => {
  return ((props.modelValue[1] - props.min) / (props.max - props.min)) * 100
}

const getWidthPercent = (): number => {
  return getRightPercent() - getLeftPercent()
}

const getValueFromPosition = (clientX: number): number => {
  if (!trackRef.value) return props.modelValue[0]

  const trackRect = trackRef.value.querySelector('.absolute.top-3')?.getBoundingClientRect()
  if (!trackRect) return props.modelValue[0]
  
  const percent = Math.max(0, Math.min(1, (clientX - trackRect.left) / trackRect.width))
  const value = props.min + percent * (props.max - props.min)
  const steppedValue = Math.round(value / props.step) * props.step
  return Math.max(props.min, Math.min(props.max, steppedValue))
}

const startDrag = (type: 'min' | 'max', event: MouseEvent): void => {
  dragging.value = type
  handleDrag(event)
  document.addEventListener('mousemove', handleDrag)
  document.addEventListener('mouseup', stopDrag)
}

const handleDrag = (event: MouseEvent): void => {
  if (!dragging.value) return
  
  const value = getValueFromPosition(event.clientX)
  
  if (dragging.value === 'min' && value <= props.modelValue[1]) {
    emit('update:modelValue', [value, props.modelValue[1]])
  } else if (dragging.value === 'max' && value >= props.modelValue[0]) {
    emit('update:modelValue', [props.modelValue[0], value])
  }
}

const handleTrackClick = (event: MouseEvent): void => {
  if (dragging.value) return // Don't handle clicks while dragging
  
  const value = getValueFromPosition(event.clientX)
  const leftDist = Math.abs(value - props.modelValue[0])
  const rightDist = Math.abs(value - props.modelValue[1])
  
  // Move the closer thumb
  if (leftDist < rightDist && value <= props.modelValue[1]) {
    emit('update:modelValue', [value, props.modelValue[1]])
  } else if (value >= props.modelValue[0]) {
    emit('update:modelValue', [props.modelValue[0], value])
  }
}

const stopDrag = (): void => {
  dragging.value = null
  document.removeEventListener('mousemove', handleDrag)
  document.removeEventListener('mouseup', stopDrag)
}

onUnmounted(() => {
  document.removeEventListener('mousemove', handleDrag)
  document.removeEventListener('mouseup', stopDrag)
})
</script>
