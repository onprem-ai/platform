<script setup lang="ts">
import { cn } from '@/lib/utils'
import {
  SliderRange,
  SliderRoot,
  SliderThumb,
  SliderTrack,
  type SliderRootEmits,
  type SliderRootProps,
} from 'reka-ui'
import { computed, type HTMLAttributes } from 'vue'
import { useForwardPropsEmits } from 'reka-ui'

const props = withDefaults(
  defineProps<
    SliderRootProps & {
      class?: HTMLAttributes['class']
      thumbClass?: HTMLAttributes['class']
    }
  >(),
  {
    orientation: 'horizontal',
  }
)

const emits = defineEmits<SliderRootEmits>()

const delegatedProps = computed(() => {
  const { class: _, thumbClass: __, ...delegated } = props
  return delegated
})

const forwarded = useForwardPropsEmits(delegatedProps, emits)
</script>

<template>
  <SliderRoot
    :class="
      cn(
        'relative flex w-full touch-none select-none items-center',
        props.class,
      )
    "
    v-bind="forwarded"
  >
    <SliderTrack
      class="relative h-2 w-full grow overflow-hidden rounded-full bg-secondary"
    >
      <SliderRange class="absolute h-full bg-primary" />
    </SliderTrack>
    <SliderThumb
      v-for="(_, key) in modelValue"
      :key="key"
      :class="cn('block h-5 w-5 rounded-full border-2 border-primary bg-background ring-offset-background transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 disabled:pointer-events-none disabled:opacity-50', thumbClass)"
    />
  </SliderRoot>
</template>
