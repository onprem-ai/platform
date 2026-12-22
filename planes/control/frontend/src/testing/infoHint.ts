import { DOMWrapper } from '@vue/test-utils'
import { expect, vi } from 'vitest'

/**
 * Open an info icon (`components/InfoHint.vue`) the way a person does, and wait until
 * its text is drawn. The text is drawn through a portal into the document's body,
 * outside the page's own element, so it is read from `document.body`; the icon must be
 * in the document (a wrapper mounted with `attachTo: document.body`).
 *
 * The click is the test utilities' own, as in `InfoHint.test.ts`: the popover opens
 * one tick after it.
 */
export async function openInfoHint(icon: Element, sentences: string[]): Promise<void> {
  await new DOMWrapper(icon).trigger('click')
  await vi.waitFor(() => expect(icon.getAttribute('aria-expanded')).toBe('true'))
  await vi.waitFor(() => {
    for (const sentence of sentences) expect(document.body.textContent).toContain(sentence)
  })
}
