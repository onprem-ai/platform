/**
 * The reusable image preview dialog: closed until something asks for it, then
 * showing exactly the source it was handed -- fitted to the viewport, never
 * cropped, closable by button or overlay. Pinned here so the open-by-name
 * contract (the same shape CurlExamplesDialog established) cannot silently
 * change under its callers.
 */

import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'

import ImagePreviewDialog from '@/components/ImagePreviewDialog.vue'

let wrapper: VueWrapper | null = null
let dialog: InstanceType<typeof ImagePreviewDialog> | null = null

function mountDialog(): void {
  wrapper = mount(ImagePreviewDialog, { attachTo: document.body })
  dialog = wrapper.vm as InstanceType<typeof ImagePreviewDialog>
}

function renderedImage(): HTMLImageElement | null {
  return document.body.querySelector<HTMLImageElement>('img')
}

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  dialog = null
  document.body.innerHTML = ''
})

describe('the image preview dialog', () => {
  it('shows nothing until something opens it', () => {
    mountDialog()

    expect(renderedImage()).toBeNull()
  })

  it('shows exactly the source it was handed, with the title', async () => {
    mountDialog()

    dialog?.openDialog('data:image/png;base64,thumb-bytes', 'Attached image')
    await vi.waitFor(() => {
      expect(renderedImage()).not.toBeNull()
    })

    const image = renderedImage()
    expect(image?.getAttribute('src')).toBe('data:image/png;base64,thumb-bytes')
    expect(document.body.textContent).toContain('Attached image')
    // Fitted, never cropped: the sizing is the preview's whole point.
    expect(image?.className).toContain('object-contain')
  })

  it('closes by its close button', async () => {
    mountDialog()
    dialog?.openDialog('data:image/png;base64,thumb-bytes', 'Attached image')
    await vi.waitFor(() => {
      expect(renderedImage()).not.toBeNull()
    })

    const close = [...document.body.querySelectorAll('button')].find(
      (button) => button.getAttribute('aria-label') === 'Close'
        || button.textContent?.trim() === 'Close',
    )
    close?.click()
    await vi.waitFor(() => {
      expect(renderedImage()).toBeNull()
    })
  })
})
