import { describe, expect, it } from 'vitest'

import { formatDuration } from './formatDate'

describe('formatDuration', () => {
  it.each([
    [0, '0s'],
    [45, '45s'],
    [300, '5m'],
    [5400, '1h 30m'],
    [3661, '1h 1m 1s'],
  ])('writes %d seconds as %s', (seconds, text) => {
    expect(formatDuration(seconds)).toBe(text)
  })
})
