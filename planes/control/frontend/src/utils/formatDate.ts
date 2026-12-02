/**
 * Shared date label formatting for status/monitoring components
 * (bar charts, event dots, event detail dialogs).
 * Output is intentionally en-US regardless of browser locale so bars,
 * tooltips, and dialogs stay consistent with each other.
 */

/** "Mon, Jul 14" from a Date instance. */
export function formatWeekdayMonthDay(date: Date): string {
  return date.toLocaleDateString('en-US', { weekday: 'short', month: 'short', day: 'numeric' })
}

/** "Mon, Jul 14" from a calendar date string ("YYYY-MM-DD"), interpreted in the local timezone. */
export function formatDate(dateStr: string): string {
  return formatWeekdayMonthDay(new Date(dateStr + 'T00:00:00'))
}

/** "Jul 14" from a calendar date string ("YYYY-MM-DD"), interpreted in the local timezone. */
export function formatDateShort(dateStr: string): string {
  const date = new Date(dateStr + 'T00:00:00')
  return date.toLocaleDateString('en-US', { month: 'short', day: 'numeric' })
}
