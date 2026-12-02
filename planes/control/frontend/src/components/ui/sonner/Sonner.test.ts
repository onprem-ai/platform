import { readdir, readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { toast } from 'vue-sonner'
import { Toaster } from '@/components/ui/sonner'

const SOURCE_ROOT = join(__dirname, '..', '..', '..')

async function sourceFiles(directory: string): Promise<string[]> {
  const entries = await readdir(directory, { withFileTypes: true })
  const nested = await Promise.all(entries.map(async (entry) => {
    const path = join(directory, entry.name)
    if (entry.isDirectory()) return sourceFiles(path)
    return /\.(vue|ts)$/.test(entry.name) && !entry.name.endsWith('.test.ts') ? [path] : []
  }))
  return nested.flat()
}

afterEach(() => {
  toast.dismiss()
  document.body.innerHTML = ''
})

describe('Toaster', () => {
  it.each(['success', 'error', 'warning', 'info'] as const)(
    'shows a %s toast without an outcome icon',
    async (type) => {
      const wrapper = mount(Toaster, { attachTo: document.body })
      toast[type](`___probe___ ${type}`)
      await nextTick()
      await new Promise((resolve) => setTimeout(resolve, 0))
      const shown = document.body.querySelector<HTMLElement>(`[data-sonner-toast][data-type="${type}"]`)
      expect(shown?.textContent).toContain(`___probe___ ${type}`)
      const icon = shown!.querySelector('[data-icon]')
      // vue-sonner draws the icon box for a typed toast: empty, and hidden.
      expect(icon?.querySelector('svg') ?? null).toBeNull()
      expect(icon?.className ?? '').toContain(`group-data-[type=${type}]:hidden`)
      wrapper.unmount()
    },
  )

  it('is the one place that decides toast icons: no toast sets one of its own', async () => {
    const offenders: string[] = []
    for (const path of await sourceFiles(SOURCE_ROOT)) {
      const source = await readFile(path, 'utf8')
      if (/toast\.(?:success|error|warning|info|message|custom|promise)\([^)]*\bicon\s*:/s.test(source)) {
        offenders.push(path)
      }
    }
    expect(offenders).toEqual([])
  })
})
