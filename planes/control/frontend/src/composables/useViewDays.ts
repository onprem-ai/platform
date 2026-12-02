import { ref, watch } from 'vue'
import type { Ref } from 'vue'

export type ViewDays = 1 | 3 | 30

const STORAGE_KEY = 'shared-view-days'
const VALID_VALUES = new Set<number>([1, 3, 30])

export function useViewDays(): Ref<ViewDays> {
  const stored = localStorage.getItem(STORAGE_KEY)
  const initial = stored && VALID_VALUES.has(Number(stored)) ? Number(stored) as ViewDays : 3

  const viewDays = ref<ViewDays>(initial)

  watch(viewDays, (v) => {
    if (v) localStorage.setItem(STORAGE_KEY, String(v))
  })

  return viewDays
}
