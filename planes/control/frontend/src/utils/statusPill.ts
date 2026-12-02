/**
 * The four status-pill styles every live-state list in this frontend uses.
 *
 * They live here rather than in one of the phase modules because model artifacts
 * and inference service replicas are different vocabularies that must nevertheless
 * read the same on a card: neutral for waiting, primary for moving or healthy,
 * amber for something an operator may need to watch, destructive for failed.
 */
export const PILL_NEUTRAL = 'bg-muted text-muted-foreground'
export const PILL_AMBER = 'bg-amber-500/10 text-amber-600 dark:text-amber-300'
export const PILL_DESTRUCTIVE = 'bg-destructive/10 text-destructive'
export const PILL_PRIMARY = 'bg-primary/10 text-primary'
