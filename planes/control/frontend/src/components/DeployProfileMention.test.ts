import { describe, expect, it } from 'vitest'
import { mount, RouterLinkStub } from '@vue/test-utils'
import DeployProfileMention from '@/components/DeployProfileMention.vue'
import { RouteNames } from '@/router/route-names'

// One deploy profile, named the same way everywhere: linked to its overview by the pair
// that identifies it, and never linked by its path alone.
function mountMention(props: { modelCatalogId: string | null | undefined; deployProfilePath: string; displayName?: string | null }) {
  return mount(DeployProfileMention, { props, global: { stubs: { RouterLink: RouterLinkStub } } })
}

describe('DeployProfileMention', () => {
  it('links the profile to its overview by its catalog and path, its slashes kept', () => {
    const mention = mountMention({ modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/qwen38-27b-nvfp4' })
    const link = mention.getComponent(RouterLinkStub)
    expect(link.props('to')).toEqual({
      name: RouteNames.DeployProfile,
      params: { modelCatalogId: 'onprem-ai', deployProfilePath: ['rtx6k', 'qwen38-27b-nvfp4'] },
    })
    expect(mention.text()).toBe('rtx6k/qwen38-27b-nvfp4')
    expect(link.attributes('title')).toContain('onprem-ai / rtx6k/qwen38-27b-nvfp4')
  })

  it('links a profile from a pushed catalog the same way', () => {
    const mention = mountMention({ modelCatalogId: '___probe___-pushed', deployProfilePath: 'rtx6k/model-a' })
    expect(mention.getComponent(RouterLinkStub).props('to')).toMatchObject({
      params: { modelCatalogId: '___probe___-pushed', deployProfilePath: ['rtx6k', 'model-a'] },
    })
  })

  it('shows the display name when it has one', () => {
    const mention = mountMention({
      modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/qwen38-27b-nvfp4', displayName: 'Qwen 3.8 27B',
    })
    expect(mention.text()).toBe('Qwen 3.8 27B')
  })

  it('does not link, and does not fail, when the catalog id is absent from the data', () => {
    // A control plane that does not send model_catalog_id yet: the page draws the
    // mention unlinked instead of a link the router cannot build (error report
    // 01a18663-9b59-7549-82bd-753992c09d96 was that render failing).
    const mention = mountMention({ modelCatalogId: undefined, deployProfilePath: 'rtx6k/model-a' })
    expect(mention.findComponent(RouterLinkStub).exists()).toBe(false)
    expect(mention.text()).toBe('rtx6k/model-a')
  })

  it('does not link a profile whose catalog it does not know', () => {
    const mention = mountMention({ modelCatalogId: null, deployProfilePath: 'rtx6k/model-a' })
    expect(mention.findComponent(RouterLinkStub).exists()).toBe(false)
    expect(mention.text()).toBe('rtx6k/model-a')
  })
})
