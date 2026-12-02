import { ref, provide, inject, type Ref } from 'vue'

const HOVER_KEY = Symbol('hoverSync')

export function provideHoverSync(): Ref<number | null> {
  const hoveredIdx = ref<number | null>(null)
  provide(HOVER_KEY, hoveredIdx)
  return hoveredIdx
}

export function useHoverSync(): Ref<number | null> {
  return inject<Ref<number | null>>(HOVER_KEY, ref(null))
}
