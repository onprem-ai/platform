/**
 * Escape HTML-special characters for strings interpolated into raw HTML
 * (e.g. unovis crosshair tooltip templates, which bypass Vue's escaping).
 */
const HTML_ESCAPES: Record<string, string> = {
  '&': '&amp;',
  '<': '&lt;',
  '>': '&gt;',
  '"': '&quot;',
  "'": '&#39;',
}

export function escapeHtml(raw: string): string {
  // One pass over the string: each character is escaped exactly once, so the
  // "&" of an entity produced here is never escaped a second time.
  return raw.replace(/[&<>"']/g, (character) => HTML_ESCAPES[character])
}
