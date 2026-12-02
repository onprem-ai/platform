/**
 * How a replica's deploy stage and a model name's availability look: the label, the
 * pill and dot colours, and whether a spinner belongs beside them.
 *
 * The control plane computes the stage, the availability and their reasons
 * (`control_plane/replica_deploy_stages.py`); this module only gives each value its
 * presentation, so every surface (the APIs page, the replica card, the playground
 * rail) draws one value the same way. The colours follow the stage table: an
 * expected wait is neutral or primary with a spinner, something an operator should
 * look at is amber, a failure is red.
 */
import type { ReplicaDeployStage, RoutingModelAvailability } from '@/stores/liveStats'
import { PILL_AMBER, PILL_DESTRUCTIVE, PILL_NEUTRAL, PILL_PRIMARY } from '@/utils/statusPill'

export interface StagePresentation {
  /** Operator-facing label. */
  label: string
  /** Tailwind classes for a pill. */
  pillClass: string
  /** Tailwind class for a status dot. */
  dotClass: string
  /** The work is expected and in progress: a spinner belongs beside it. */
  inProgress: boolean
}

const DOT_GREEN = 'bg-emerald-500'
const DOT_PRIMARY = 'bg-primary'
const DOT_NEUTRAL = 'bg-muted-foreground/50'
const DOT_AMBER = 'bg-amber-500'
const DOT_RED = 'bg-destructive'

const PILL_GREEN = 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'

const STAGE_PRESENTATION: Record<ReplicaDeployStage, StagePresentation> = {
  PREPARING: { label: 'Preparing', pillClass: PILL_NEUTRAL, dotClass: DOT_NEUTRAL, inProgress: true },
  BLOCKED: { label: 'Blocked', pillClass: PILL_AMBER, dotClass: DOT_AMBER, inProgress: false },
  STARTING: { label: 'Starting', pillClass: PILL_PRIMARY, dotClass: DOT_PRIMARY, inProgress: true },
  SERVING: { label: 'Serving', pillClass: PILL_GREEN, dotClass: DOT_GREEN, inProgress: false },
  // Serving at its capacity: evidence of load, not of a fault, and still worth a look.
  SATURATED: { label: 'Saturated', pillClass: PILL_AMBER, dotClass: DOT_AMBER, inProgress: false },
  UNAVAILABLE: { label: 'Unavailable', pillClass: PILL_AMBER, dotClass: DOT_AMBER, inProgress: false },
  FAILED: { label: 'Failed', pillClass: PILL_DESTRUCTIVE, dotClass: DOT_RED, inProgress: false },
  STOPPING: { label: 'Stopping', pillClass: PILL_NEUTRAL, dotClass: DOT_NEUTRAL, inProgress: false },
  // Stopped on purpose by its server's maintenance; it stays deployed.
  HELD: { label: 'Stopped for maintenance', pillClass: PILL_NEUTRAL, dotClass: DOT_NEUTRAL, inProgress: false },
}

const AVAILABILITY_PRESENTATION: Record<RoutingModelAvailability, StagePresentation> = {
  SERVING: { label: 'Serving', pillClass: PILL_GREEN, dotClass: DOT_GREEN, inProgress: false },
  SATURATED: { label: 'Saturated', pillClass: PILL_AMBER, dotClass: DOT_AMBER, inProgress: false },
  DEGRADED: { label: 'Degraded', pillClass: PILL_AMBER, dotClass: DOT_AMBER, inProgress: false },
  DEPLOYING: { label: 'Deploying', pillClass: PILL_PRIMARY, dotClass: DOT_PRIMARY, inProgress: true },
  NOT_SERVING: { label: 'Not serving', pillClass: PILL_DESTRUCTIVE, dotClass: DOT_RED, inProgress: false },
}

/** A value from a control plane newer than this frontend: its own words, neutral. */
function unknownPresentation(value: string): StagePresentation {
  const words = value.toLowerCase().replace(/_/g, ' ')
  return {
    label: words.charAt(0).toUpperCase() + words.slice(1),
    pillClass: PILL_NEUTRAL,
    dotClass: DOT_NEUTRAL,
    inProgress: false,
  }
}

export function describeDeployStage(stage: string): StagePresentation {
  return (STAGE_PRESENTATION as Record<string, StagePresentation>)[stage] ?? unknownPresentation(stage)
}

export function describeAvailability(availability: string): StagePresentation {
  return (
    (AVAILABILITY_PRESENTATION as Record<string, StagePresentation>)[availability]
    ?? unknownPresentation(availability)
  )
}
