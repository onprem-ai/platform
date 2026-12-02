/**
 * Format a token/CU count for display.
 * - >=1M → "1.2M" or "20M" (one decimal only when < 10)
 * - >=1K → "3.4K" or "20K"
 * - <1K  → plain integer with locale separators
 */
export function formatTokenCount(count: number | null | undefined): string {
  if (count === null || count === undefined) return '--'

  if (count >= 1_000_000) {
    const scaled = count / 1_000_000
    return `${smartRound(scaled)}M`
  }
  if (count >= 1_000) {
    const scaled = count / 1_000
    return `${smartRound(scaled)}K`
  }
  return Math.round(count).toLocaleString()
}

/**
 * Round an already-scaled value for abbreviated display ("3.4", "12").
 * Shows one decimal only when the value is below `oneDecimalBelow` and the
 * decimal is nonzero; above that it rounds to an integer.
 * - default 10: token counts ("3.4K", "12K")
 * - 0: always round to an integer ("33" for context lengths)
 */
export function smartRound(value: number, oneDecimalBelow = 10): string {
  if (value < oneDecimalBelow) {
    const rounded = Math.round(value * 10) / 10
    return rounded % 1 === 0 ? String(rounded) : rounded.toFixed(1)
  }
  return String(Math.round(value))
}
