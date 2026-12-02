/**
 * The time window a page's live charts show, kept in the page's URL (`?window=10`).
 *
 * The URL is the one place the choice lives: a refresh or a shared link shows the
 * same window, and each page has its own, because each page has its own URL. The
 * page asks for the window it finds there; the backend decides which windows exist,
 * which one a request without a valid choice gets, and says both in every snapshot
 * (`window_minutes`, `window_minutes_choices`, `default_window_minutes`). The picker
 * renders exactly that.
 */

import { computed, onActivated, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useLiveStatsStore } from '@/stores/liveStats'
import type { LiveChartChannel } from '@/stores/liveStats'

export const LIVE_CHART_WINDOW_QUERY_PARAMETER = 'window'

/** What a live chart snapshot says about its window. */
export interface LiveChartWindowFacts {
  window_minutes: number
  window_minutes_choices: number[]
  default_window_minutes: number
}

/** The window the URL names, as the number the subscription carries; null when it
 * names none. Whether the backend offers it is the backend's answer, not this one. */
export function windowMinutesFromQuery(value: unknown): number | null {
  const raw = Array.isArray(value) ? value[0] : value
  if (typeof raw !== 'string' || !/^\d+$/.test(raw)) return null
  return Number(raw)
}

export function useLiveChartWindow(
  channel: LiveChartChannel,
  facts: () => LiveChartWindowFacts | null,
) {
  const store = useLiveStatsStore()
  const route = useRoute()
  const router = useRouter()
  // The route this page lives on: under KeepAlive the page stays mounted while
  // another page's URL is current, and that URL says nothing about this page.
  const ownRouteName = route.name

  const requested = computed(() =>
    windowMinutesFromQuery(route.query[LIVE_CHART_WINDOW_QUERY_PARAMETER]),
  )

  watch(
    requested,
    (windowMinutes) => {
      if (route.name !== ownRouteName) return
      store.setChartWindowMinutes(channel, windowMinutes)
    },
    { immediate: true },
  )
  // Back on this page: its URL holds its window again.
  onActivated(() => {
    store.setChartWindowMinutes(channel, requested.value)
  })

  /** The window the charts show now, as the backend says; null before the first snapshot. */
  const windowMinutes = computed(() => facts()?.window_minutes ?? null)
  const windowMinutesChoices = computed(() => facts()?.window_minutes_choices ?? null)

  function selectWindowMinutes(windowMinutes: number): void {
    const query = { ...route.query }
    if (windowMinutes === facts()?.default_window_minutes) {
      delete query[LIVE_CHART_WINDOW_QUERY_PARAMETER]
    } else {
      query[LIVE_CHART_WINDOW_QUERY_PARAMETER] = String(windowMinutes)
    }
    void router.replace({ query })
  }

  return { windowMinutes, windowMinutesChoices, selectWindowMinutes }
}
