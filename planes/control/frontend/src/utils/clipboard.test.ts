/**
 * The clipboard helper's two paths and its failures that must be visible.
 *
 * A copy that silently does nothing is indistinguishable from a broken button, which
 * is exactly how a dead copy button goes unreported: the async API's rejection reason
 * is logged, and when the fallback fails too, the toast says what to do instead.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { toast } from 'vue-sonner'
import { copyToClipboard } from '@/utils/clipboard'

vi.mock('vue-sonner', () => ({
  toast: { success: vi.fn(), error: vi.fn(), loading: vi.fn(), dismiss: vi.fn() },
}))

const success = vi.mocked(toast.success)
const error = vi.mocked(toast.error)

const originalClipboard = navigator.clipboard

beforeEach(() => {
  success.mockReset()
  error.mockReset()
})

afterEach(() => {
  // happy-dom's navigator may or may not carry a clipboard; whatever the suite ran
  // without is restored so other tests see the default.
  Object.defineProperty(navigator, 'clipboard', {
    value: originalClipboard,
    configurable: true,
  })
  delete (document as unknown as { execCommand?: unknown }).execCommand
})

function withoutClipboardApi(): void {
  Object.defineProperty(navigator, 'clipboard', {
    value: undefined,
    configurable: true,
  })
}

describe('copyToClipboard', () => {
  it('uses the async clipboard API when the context is secure and it works', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    })

    await copyToClipboard('text', 'Copied the thing')

    expect(writeText).toHaveBeenCalledWith('text')
    expect(success).toHaveBeenCalledWith('Copied the thing', { duration: 2000 })
  })

  it('falls back to the document-selection path when the API is unavailable, and says it copied', async () => {
    withoutClipboardApi()
    // The span exists only during the copy, so what it carried is captured at the
    // moment execCommand runs -- the moment that decides what lands in the clipboard.
    // Held in an object so the assignment inside the callback stays visible to the
    // type checker, which otherwise narrows a closed-over `let` to its initial null.
    const atCopyTime: { span: HTMLSpanElement | null } = { span: null }
    const execCommand = vi.fn(() => {
      atCopyTime.span = document.body.querySelector('span')
      return true
    })
    ;(document as unknown as { execCommand: typeof execCommand }).execCommand = execCommand

    await copyToClipboard('the command', 'Copied')

    expect(execCommand).toHaveBeenCalledWith('copy')
    // At the moment of the copy, the document carried an off-screen span holding the
    // text as the document's selection -- that is what execCommand copies.
    expect(atCopyTime.span?.textContent).toBe('the command')
    expect(atCopyTime.span?.style.left).toBe('-9999px')
    expect(success).toHaveBeenCalledWith('Copied', { duration: 2000 })
    // And the span is gone afterwards, leaving the DOM as it was.
    expect(document.body.querySelector('span')).toBeNull()
  })

  it('the fallback moves no focus, so no dialog focus trap can fight it', async () => {
    // The bug this pins: inside a dialog, focusing a node outside the dialog makes the
    // trap pull focus back between select() and execCommand('copy'), and the copy
    // silently copies nothing. The fix is that the fallback never calls focus() at
    // all -- asserted by watching every element focus in the document.
    withoutClipboardApi()
    const focusCalls: string[] = []
    const originalFocus = HTMLElement.prototype.focus
    HTMLElement.prototype.focus = function focusSpy() {
      focusCalls.push(this.tagName)
    }
    const execCommand = vi.fn().mockReturnValue(true)
    ;(document as unknown as { execCommand: typeof execCommand }).execCommand = execCommand
    try {
      await copyToClipboard('the command')
    } finally {
      HTMLElement.prototype.focus = originalFocus
    }

    expect(execCommand).toHaveBeenCalledWith('copy')
    expect(focusCalls).toEqual([])
  })

  it('logs the API rejection rather than swallowing it, then falls back', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    const writeText = vi.fn().mockRejectedValue(new Error('Document is not focused'))
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    })
    const execCommand = vi.fn().mockReturnValue(true)
    ;(document as unknown as { execCommand: typeof execCommand }).execCommand = execCommand

    await copyToClipboard('text')

    expect(consoleError).toHaveBeenCalled()
    expect(String(consoleError.mock.calls[0][1])).toContain('Document is not focused')
    expect(execCommand).toHaveBeenCalledWith('copy')
    consoleError.mockRestore()
  })

  it('when both paths fail, the toast tells the operator what to do instead', async () => {
    withoutClipboardApi()
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    const execCommand = vi.fn().mockReturnValue(false)
    ;(document as unknown as { execCommand: typeof execCommand }).execCommand = execCommand

    await copyToClipboard('text')

    expect(error).toHaveBeenCalled()
    const [message, options] = error.mock.calls[0]
    expect(message).toBe('Copy failed')
    expect(String(options?.description)).toContain('Ctrl+C')
    consoleError.mockRestore()
  })
})
