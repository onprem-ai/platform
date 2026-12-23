/**
 * Ordering and status wording for inference nodes, shared by the Servers
 * page cards, the Downloads page and the download-target dialog so every
 * list of inference nodes reads the same way.
 */
import type { RouteLocationRaw } from 'vue-router'
import { RouteNames } from '@/router/route-names'
import type { InferenceNodeOverview } from '@/stores/liveStats'
import type { OperatorConnectionStatus } from '@/types'

export function inferenceNodeStatePriority(node: InferenceNodeOverview): number {
  if (node.connection_status === 'connected') return 0
  if (node.operator_connection_status.status === 'reconnecting') return 1
  if (node.connection_status === 'disconnected') return 2
  return 3
}

export function inferenceNodeDisplayName(node: InferenceNodeOverview): string {
  return node.hostname
}

/** The Servers page showing one server: its name in the page's search (?search=),
 *  which matches the name every surface shows, the nickname or the hostname. */
export function serverPageLinkFor(inferenceNodeDisplayName: string): RouteLocationRaw {
  return { name: RouteNames.Servers, query: { search: inferenceNodeDisplayName } }
}

/** Connected first, then active before removed, then by name. */
export function sortInferenceNodes(nodes: InferenceNodeOverview[]): InferenceNodeOverview[] {
  return [...nodes].sort((left, right) => {
    const priorityDifference = inferenceNodeStatePriority(left) - inferenceNodeStatePriority(right)
    if (priorityDifference !== 0) return priorityDifference
    const administrativeDifference = Number(left.administrative_state !== 'active')
      - Number(right.administrative_state !== 'active')
    if (administrativeDifference !== 0) return administrativeDifference
    return inferenceNodeDisplayName(left).localeCompare(inferenceNodeDisplayName(right))
  })
}

export function inferenceNodeStatusLabel(node: InferenceNodeOverview): string {
  if (node.administrative_state === 'removed') return 'Removed'
  // The control plane's own label: Updating and Update failed while a software update
  // the operator requested explains a drop, the plain connection otherwise.
  return node.operator_connection_status.label
}

/** The control plane's sentence for the node's connection, for the badge's title. */
export function inferenceNodeStatusTitle(node: InferenceNodeOverview): string {
  return node.operator_connection_status.message
}

/** The badge colour per connection status the control plane answers: a restart the
 * operator asked for reads as work in progress, never as an alarm. */
const OPERATOR_CONNECTION_STATUS_CLASSES: Record<OperatorConnectionStatus['status'], string> = {
  connected: 'border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
  degraded: 'border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300',
  reconnecting: 'border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300',
  updating: 'border-sky-500/40 bg-sky-500/10 text-sky-700 dark:text-sky-300',
  update_failed: 'border-destructive/40 bg-destructive/10 text-destructive',
  disconnected: 'border-border bg-muted text-muted-foreground',
  lost: 'border-destructive/40 bg-destructive/10 text-destructive',
}

/** The maintenance badge's colour: planned work, never an alarm. */
export const MAINTENANCE_BADGE_CLASS = 'border-sky-500/40 bg-sky-500/10 text-sky-700 dark:text-sky-300'

export function inferenceNodeStatusClass(node: InferenceNodeOverview): string {
  return OPERATOR_CONNECTION_STATUS_CLASSES[node.operator_connection_status.status]
}
