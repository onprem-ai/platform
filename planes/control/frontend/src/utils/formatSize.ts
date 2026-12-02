/**
 * Human-readable byte sizes.
 *
 * `formatSize` is decimal (SI): 1 GB = 1 000 000 000 bytes. Use it for files on
 * disk, storage capacity, downloads, and transfer rates, where operators compare
 * against publisher-stated sizes and disk labels, which are decimal.
 *
 * `formatMemorySize` is binary (IEC): 1 GiB = 1 073 741 824 bytes, labelled as
 * such. Use it for RAM and GPU memory, which are sold and reported in binary units.
 *
 * Digit rules shared by both:
 * - Two or more digits before the decimal point: no decimals (e.g. 12 GB)
 * - One digit before the decimal point: one decimal (e.g. 5.2 GB)
 * - Zero before the decimal point: up to 5 decimals, trailing zeros removed
 */
const DECIMAL_UNITS: readonly [number, string][] = [
  [1000 ** 4, 'TB'],
  [1000 ** 3, 'GB'],
  [1000 ** 2, 'MB'],
  [1000, 'kB'],
]

const BINARY_UNITS: readonly [number, string][] = [
  [1024 ** 4, 'TiB'],
  [1024 ** 3, 'GiB'],
  [1024 ** 2, 'MiB'],
  [1024, 'KiB'],
]

function formatWithUnits(bytes: number, units: readonly [number, string][]): string {
  if (!bytes && bytes !== 0) return '-'
  const match = units.find(([base]) => bytes >= base)
  if (!match) return `${bytes} B`
  const [base, unit] = match
  const value = bytes / base
  const intPart = Math.floor(value)
  if (intPart >= 10) return `${Math.round(value)} ${unit}`
  if (intPart > 0) return `${value.toFixed(1)} ${unit}`
  const trimmed = value.toFixed(5).replace(/\.?0+$/, '')
  return trimmed === '0' ? `0 ${unit}` : `${trimmed} ${unit}`
}

export function formatSize(bytes: number): string {
  return formatWithUnits(bytes, DECIMAL_UNITS)
}

export function formatMemorySize(bytes: number): string {
  return formatWithUnits(bytes, BINARY_UNITS)
}

/**
 * What a memory ledger (a GPU's VRAM, a node's RAM) has left to allocate, as the
 * control plane computed it: `N/A` when the total is not reported, `overbooked by
 * 8 GiB` when it is negative, the size otherwise.
 */
export function freeMemoryLabel(freeBytes: number | null): string {
  if (freeBytes === null) return 'N/A'
  if (freeBytes < 0) return `overbooked by ${formatMemorySize(-freeBytes)}`
  return formatMemorySize(freeBytes)
}

/**
 * One ledger as one line, `12 GiB free · 84 GiB allocated / 96 GiB total`, from the
 * figures the control plane computed, with `N/A` for a part the node did not report.
 */
export function memoryLedgerLine(
  freeBytes: number | null,
  allocatedBytes: number,
  totalBytes: number | null,
): string {
  const free = freeBytes !== null && freeBytes < 0
    ? freeMemoryLabel(freeBytes)
    : `${freeMemoryLabel(freeBytes)} free`
  const total = totalBytes === null ? 'N/A' : formatMemorySize(totalBytes)
  return `${free} · ${formatMemorySize(allocatedBytes)} allocated / ${total} total`
}
