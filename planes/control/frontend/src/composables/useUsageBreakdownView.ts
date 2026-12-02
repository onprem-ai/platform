import { ref, watch } from 'vue'
import type { Ref } from 'vue'

export type UsageBreakdownView = 'model' | 'api_key'

const STORAGE_KEY = 'usage-breakdown-view'
const VALID_VALUES = new Set<string>(['model', 'api_key'])

export function useUsageBreakdownView(): Ref<UsageBreakdownView> {
  const stored = localStorage.getItem(STORAGE_KEY)
  const initial = stored && VALID_VALUES.has(stored) ? stored as UsageBreakdownView : 'model'

  const breakdownView = ref<UsageBreakdownView>(initial)

  watch(breakdownView, (v) => {
    if (v) localStorage.setItem(STORAGE_KEY, v)
  })

  return breakdownView
}
