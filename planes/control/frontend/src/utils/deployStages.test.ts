/**
 * The presentation of every stage and availability the control plane sends: a label,
 * and a colour that tells expected work from something to look at.
 */
import { describe, expect, it } from 'vitest'
import { describeAvailability, describeDeployStage } from '@/utils/deployStages'
import { PILL_AMBER, PILL_DESTRUCTIVE } from '@/utils/statusPill'

describe('describeDeployStage', () => {
  it('draws a saturated replica amber: serving, at its capacity, worth a look', () => {
    const saturated = describeDeployStage('SATURATED')
    expect(saturated.label).toBe('Saturated')
    expect(saturated.pillClass).toBe(PILL_AMBER)
    expect(saturated.inProgress).toBe(false)
  })

  it('shows a stage from a newer control plane in its own words', () => {
    expect(describeDeployStage('QUIESCING').label).toBe('Quiescing')
  })
})

describe('describeAvailability', () => {
  it('draws a saturated model amber, distinct from a model that does not serve', () => {
    const saturated = describeAvailability('SATURATED')
    expect(saturated.label).toBe('Saturated')
    expect(saturated.dotClass).toBe('bg-amber-500')
    expect(describeAvailability('NOT_SERVING').pillClass).toBe(PILL_DESTRUCTIVE)
  })

  it('gives every value the control plane sends a label of its own', () => {
    expect(
      ['SERVING', 'SATURATED', 'DEGRADED', 'DEPLOYING', 'NOT_SERVING'].map(
        (value) => describeAvailability(value).label,
      ),
    ).toEqual(['Serving', 'Saturated', 'Degraded', 'Deploying', 'Not serving'])
  })
})
