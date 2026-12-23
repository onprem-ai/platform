/**
 * How the Usage page names and colours the reasons of unsuccessful requests. The backend
 * decides which requests are unsuccessful and why; this file only says how a reason reads.
 */

export type UnsuccessfulRequestsGroupId = 'engine' | 'limit' | 'other'

export interface UnsuccessfulRequestsGroup {
  id: UnsuccessfulRequestsGroupId
  label: string
  colorClass: string
}

/** Bottom to top in a bar, left to right in the legend. */
export const UNSUCCESSFUL_REQUESTS_GROUPS: readonly UnsuccessfulRequestsGroup[] = [
  { id: 'engine', label: 'engine failure', colorClass: 'bg-red-600 dark:bg-red-500' },
  { id: 'limit', label: 'limit reached', colorClass: 'bg-orange-500 dark:bg-orange-400' },
  { id: 'other', label: 'other', colorClass: 'bg-muted-foreground/70' },
]

const REASONS: Record<string, { label: string; group: UnsuccessfulRequestsGroupId }> = {
  upstream_failure: { label: 'Engine or connection failure', group: 'engine' },
  answer_broke_off: { label: 'Answer broke off', group: 'engine' },
  engine_answered_5xx: { label: 'Engine error (5xx)', group: 'engine' },
  concurrency_budget: { label: 'Over capacity', group: 'limit' },
  ttft_deadline: { label: 'First-token timeout', group: 'limit' },
  request_too_large: { label: 'Request too large', group: 'limit' },
  model_not_available: { label: 'Model not available', group: 'other' },
  no_such_route: { label: 'Unknown model or path (404)', group: 'other' },
  invalid_request: { label: 'Invalid request', group: 'other' },
  engine_answered_4xx: { label: 'Refused by the engine (4xx)', group: 'other' },
  missing_api_key: { label: 'Missing API gateway key', group: 'other' },
  invalid_api_key: { label: 'Wrong API gateway key', group: 'other' },
  revoked_api_key: { label: 'Revoked API gateway key', group: 'other' },
  auth_unavailable: { label: 'API gateway key could not be checked', group: 'other' },
  client_disconnected: { label: 'Client left before the answer', group: 'other' },
  client_disconnected_during_answer: { label: 'Client left during the answer', group: 'other' },
}

/** A reason this page does not know yet shows as the backend spells it, never not at all. */
export function unsuccessfulReasonLabel(reason: string): string {
  return REASONS[reason]?.label ?? reason
}

export function unsuccessfulReasonGroup(reason: string): UnsuccessfulRequestsGroup {
  const id = REASONS[reason]?.group ?? 'other'
  return UNSUCCESSFUL_REQUESTS_GROUPS.find(group => group.id === id)!
}

/** The requests of each group, in the order of UNSUCCESSFUL_REQUESTS_GROUPS. */
export function countByGroup(
  reasons: readonly { reason: string; total: number }[],
): { group: UnsuccessfulRequestsGroup; total: number }[] {
  return UNSUCCESSFUL_REQUESTS_GROUPS.map(group => ({
    group,
    total: reasons
      .filter(each => unsuccessfulReasonGroup(each.reason).id === group.id)
      .reduce((sum, each) => sum + each.total, 0),
  }))
}

/** "4%", "0.3%", "<0.1%"; "N/A" without requests. */
export function formatUnsuccessfulPercent(percent: number | null): string {
  if (percent === null) return 'N/A'
  if (percent > 0 && percent < 0.1) return '<0.1%'
  return `${Number(percent.toFixed(percent < 10 ? 1 : 0))}%`
}
