import { describe, expect, it } from 'vitest'
import { windowMinutesFromQuery } from '@/composables/useLiveChartWindow'

describe('the chart window in the URL', () => {
  it('reads a whole number of minutes', () => {
    expect(windowMinutesFromQuery('10')).toBe(10)
    expect(windowMinutesFromQuery(['3', '5'])).toBe(3)
  })

  it('reads nothing from anything else, and the backend picks its default', () => {
    expect(windowMinutesFromQuery(undefined)).toBeNull()
    expect(windowMinutesFromQuery('')).toBeNull()
    expect(windowMinutesFromQuery('ten')).toBeNull()
    expect(windowMinutesFromQuery('-5')).toBeNull()
    expect(windowMinutesFromQuery('2.5')).toBeNull()
  })
})
