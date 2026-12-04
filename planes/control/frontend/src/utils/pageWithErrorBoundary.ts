/**
 * Each routed page inside its own error boundary, inside the KeepAlive.
 *
 * App.vue keeps some pages alive across navigation. The boundary cannot sit outside the
 * KeepAlive: a page that fails would replace the KeepAlive with its error card and
 * unmount every cached page with it, and a cached page failing while hidden would blank
 * the page on screen. So each page gets a wrapper of its own: the wrapper carries the
 * page's component name (KeepAlive's `include` matches it), renders the boundary, and
 * the page inside it. A failure belongs to its page, and a cached page keeps its own.
 */

import { defineComponent, h, type Component, type PropType, type VNode } from 'vue'
import PageErrorBoundary from '@/components/PageErrorBoundary.vue'

const wrappers = new WeakMap<object, Component>()

function pageNameOf(type: unknown): string | undefined {
  const named = type as { name?: string; __name?: string }
  return named.name ?? named.__name
}

/** The wrapper for one page's component: the same wrapper every time it is routed to,
 * so KeepAlive caches it like the page itself. */
export function pageWithErrorBoundary(page: VNode): Component {
  const type = page.type as object
  const known = wrappers.get(type)
  if (known !== undefined) return known
  const wrapper = defineComponent({
    name: pageNameOf(type),
    props: { page: { type: Object as PropType<VNode>, required: true } },
    setup(props) {
      return () => h(PageErrorBoundary, null, { default: () => props.page })
    },
  })
  wrappers.set(type, wrapper)
  return wrapper
}
