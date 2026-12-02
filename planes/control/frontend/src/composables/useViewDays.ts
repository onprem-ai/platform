import { ref, watch } from 'vue'
import type { Ref } from 'vue'

export type ViewDays = 1 | 3 | 30

const STORAGE_KEY = 'shared-view-days'
/** The time ranges the time-series pages offer, in the order they are drawn. */
export const VIEW_DAYS_OPTIONS: readonly { days: ViewDays; label: string }[] = [
  { days: 1, label: '24h' },
  { days: 3, label: '3d' },
  { days: 30, label: '30d' },
]
const VALID_VALUES = new Set<number>(VIEW_DAYS_OPTIONS.map((option) => option.days))

export function useViewDays(): Ref<ViewDays> {
  const stored = localStorage.getItem(STORAGE_KEY)
  const initial = stored && VALID_VALUES.has(Number(stored)) ? Number(stored) as ViewDays : 3

  const viewDays = ref<ViewDays>(initial)

  watch(viewDays, (v) => {
    if (v) localStorage.setItem(STORAGE_KEY, String(v))
  })

  return viewDays
}
