import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h } from 'vue'
import { TooltipProvider } from '@/components/ui/tooltip'
import { SidebarMenuButton, SidebarProvider } from '@/components/ui/sidebar'

// A menu item's tooltip names it only while the menu shows icons alone; with the
// menu expanded, the title is already on screen and no tooltip opens.
let wrapper: VueWrapper | null = null

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

function mountItem(open: boolean): VueWrapper {
  const Item = defineComponent(() => () =>
    h(TooltipProvider, { delayDuration: 0 }, () =>
      h(SidebarProvider, { open }, () =>
        h(SidebarMenuButton, { tooltip: '___probe___ Alerts', 'data-testid': 'item' }, () => 'Alerts'),
      ),
    ),
  )
  wrapper = mount(Item, { attachTo: document.body })
  return wrapper
}

async function hover(page: VueWrapper): Promise<void> {
  const item = page.get('[data-testid="item"]')
  await item.trigger('pointermove', { pointerType: 'mouse' })
  await item.trigger('focus')
}

describe('SidebarMenuButton', () => {
  it('shows no tooltip while the menu is expanded', async () => {
    const page = mountItem(true)
    await hover(page)
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(document.body.querySelector('[role="tooltip"]')).toBeNull()
    expect(page.get('[data-testid="item"]').attributes('data-state')).toBe('closed')
  })

  it('shows the tooltip while the menu is collapsed to its icons', async () => {
    const page = mountItem(false)
    await hover(page)
    await vi.waitFor(() =>
      expect(page.get('[data-testid="item"]').attributes('data-state')).not.toBe('closed'),
    )
    expect(document.body.textContent).toContain('___probe___ Alerts')
  })

  it('lets the pointer through its tooltip, so the rail under it still opens the menu', async () => {
    const page = mountItem(false)
    await hover(page)
    await vi.waitFor(() => expect(document.body.querySelector('[data-dismissable-layer][data-side="right"]')).not.toBeNull())
    const tooltip = document.body.querySelector('[data-dismissable-layer][data-side="right"]')!
    expect(tooltip.className).toContain('pointer-events-none')
  })
})
