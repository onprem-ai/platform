import { describe, expect, it } from 'vitest'
import { formatKilowattHours, formatKilowatts } from '@/utils/formatPower'

describe('formatKilowatts', () => {
  it.each([
    [12_300, '12 kW'],
    [9_960, '10 kW'],
    [1_200, '1.2 kW'],
    [996, '1.0 kW'],
    [178, '0.18 kW'],
    [4, '<0.01 kW'],
    [0, '0 kW'],
  ])('prints %d W as %s', (watts, expected) => {
    expect(formatKilowatts(watts)).toBe(expected)
  })
})

describe('formatKilowattHours', () => {
  it('follows the same digit rules', () => {
    expect(formatKilowattHours(12_000)).toBe('12 kWh')
    expect(formatKilowattHours(745)).toBe('0.74 kWh')
  })
})
