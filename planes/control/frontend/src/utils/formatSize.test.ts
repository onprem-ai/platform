import { describe, expect, it } from 'vitest'
import { formatMemorySize, formatSize, freeMemoryLabel, memoryLedgerLine } from '@/utils/formatSize'

// The first test in this repository. It covers a pure module that already exists,
// so a failure here means the harness is wrong, not the code.
describe('formatSize', () => {
  it('is decimal, for files and downloads', () => {
    expect(formatSize(1500)).toBe('1.5 kB')
    expect(formatSize(12_000_000_000)).toBe('12 GB')
  })

  it('prints no decimals from two digits and one below ten', () => {
    expect(formatSize(5_200_000_000)).toBe('5.2 GB')
    expect(formatSize(999)).toBe('999 B')
  })
})

describe('formatMemorySize', () => {
  it('is binary, for RAM and GPU memory', () => {
    expect(formatMemorySize(96 * 1024 ** 3)).toBe('96 GiB')
    expect(formatMemorySize(1.5 * 1024 ** 3)).toBe('1.5 GiB')
  })
})

describe('freeMemoryLabel', () => {
  it('names an unreported total, an overbooked ledger and a free size', () => {
    expect(freeMemoryLabel(null)).toBe('N/A')
    expect(freeMemoryLabel(-4 * 1024 ** 3)).toBe('overbooked by 4.0 GiB')
    expect(freeMemoryLabel(12 * 1024 ** 3)).toBe('12 GiB')
  })
})

describe('memoryLedgerLine', () => {
  it('reads free, allocated and total as one line', () => {
    expect(memoryLedgerLine(12 * 1024 ** 3, 84 * 1024 ** 3, 96 * 1024 ** 3))
      .toBe('12 GiB free · 84 GiB allocated / 96 GiB total')
    expect(memoryLedgerLine(-17 * 1024 ** 3, 48 * 1024 ** 3, 31 * 1024 ** 3))
      .toBe('overbooked by 17 GiB · 48 GiB allocated / 31 GiB total')
    expect(memoryLedgerLine(null, 0, null)).toBe('N/A free · 0 B allocated / N/A total')
  })
})
