import { describe, expect, it } from 'vitest'
import { escapeHtml } from '@/utils/escapeHtml'

describe('escapeHtml', () => {
  it('escapes every HTML-special character', () => {
    expect(escapeHtml(`<a href="x" title='y'>R&D</a>`)).toBe(
      '&lt;a href=&quot;x&quot; title=&#39;y&#39;&gt;R&amp;D&lt;/a&gt;',
    )
  })

  it('escapes an existing entity once, never twice', () => {
    expect(escapeHtml('&lt;')).toBe('&amp;lt;')
  })

  it('leaves plain text unchanged', () => {
    expect(escapeHtml('qwen3-8b 42%')).toBe('qwen3-8b 42%')
  })
})
