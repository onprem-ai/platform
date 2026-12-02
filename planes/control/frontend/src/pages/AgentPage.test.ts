import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import AgentPage from '@/pages/AgentPage.vue'

// The keys' answer the next mount reads: a function the test sets, so a refusal is
// a promise the page awaits and catches, never one a mock keeps track of.
const keys = vi.hoisted(() => ({ answer: (): Promise<unknown> => new Promise(() => undefined) }))

vi.mock('@/utils/controlPlaneApiKeyCommands', () => ({
  KEY_SCOPE_ALL_OF_ACCOUNT: 'all-of-account',
  listControlPlaneApiKeys: () => keys.answer(),
}))
vi.mock('@/stores/liveStats', () => ({
  useLiveStream: () => ({ inferenceServiceInventory: null }),
}))
vi.mock('@/composables/useAgentThreads', () => ({
  useAgentThreads: () => ({ fetchThreads: async () => [] }),
}))
const navigation = vi.hoisted(() => ({ push: vi.fn() }))
vi.mock('vue-router', () => ({
  useRoute: () => ({ params: {}, query: {}, path: '/devops-agent/chat' }),
  useRouter: () => ({ replace: vi.fn(), push: navigation.push }),
}))

function key(id: string, scopes: string[], secretUnavailableReason: string | null) {
  return {
    control_plane_api_key_id: id,
    name: id,
    scopes,
    secret_unavailable_reason: secretUnavailableReason,
  }
}

function mountPage() {
  return mount(AgentPage, {
    global: { stubs: { AgentChat: { props: ['controlPlaneApiKeyId'], template: '<div data-testid="chat" :data-key="controlPlaneApiKeyId" />' }, AgentThreadList: true } },
  })
}

beforeEach(() => {
  keys.answer = () => new Promise(() => undefined)
  navigation.push.mockReset()
})

describe('the key the DevOps agent acts with', () => {
  it('spins until the keys are read, then offers the session and the keys the agent can use', async () => {
    let answer: (value: unknown) => void = () => undefined
    const pending = new Promise((resolve) => (answer = resolve))
    keys.answer = () => pending
    const wrapper = mountPage()
    expect(wrapper.find('[data-testid="agent-access-loading"]').exists()).toBe(true)

    answer({
      control_plane_api_keys: [
        key('reader', ['metrics:read'], null),
        key('no-copy', ['all-of-account'], 'This control plane API key was created without a stored copy.'),
      ],
    })
    await flushPromises()

    const options = wrapper.findAll('[data-testid="agent-access-select"] option')
    expect(options.map((option) => option.text())).toEqual([
      'reader (1 permission)',
      'no-copy (all of my account) - not usable',
      'My session (all my permissions)',
      'Create a key for the agent...',
    ])
    expect(options[1].attributes('disabled')).toBeDefined()
    expect(options[1].attributes('title')).toContain('without a stored copy')
  })

  it('chooses the first usable key by default, and hands the session as none', async () => {
    keys.answer = async () => ({
      control_plane_api_keys: [
        key('no-copy', ['all-of-account'], 'This control plane API key was created without a stored copy.'),
        key('reader', ['metrics:read'], null),
      ],
    })
    const wrapper = mountPage()
    await flushPromises()
    expect(wrapper.find('[data-testid="chat"]').attributes('data-key')).toBe('reader')

    await wrapper.find('[data-testid="agent-access-select"]').setValue('')

    expect(wrapper.find('[data-testid="chat"]').attributes('data-key')).toBeUndefined()
  })

  it('goes to the keys page to create one, and keeps the key chosen before', async () => {
    keys.answer = async () => ({ control_plane_api_keys: [key('reader', ['metrics:read'], null)] })
    const wrapper = mountPage()
    await flushPromises()

    await wrapper.find('[data-testid="agent-access-select"]').setValue('__create-key__')
    await flushPromises()

    expect(navigation.push).toHaveBeenCalledWith({ name: 'mcp-access', query: { create: 'devops-agent' } })
    expect(wrapper.find('[data-testid="chat"]').attributes('data-key')).toBe('reader')
  })

  it('stays on the session when no key is usable', async () => {
    keys.answer = async () => ({
      control_plane_api_keys: [key('no-copy', ['all-of-account'], 'Created without a stored copy.')],
    })
    const wrapper = mountPage()
    await flushPromises()

    expect(wrapper.find('[data-testid="chat"]').attributes('data-key')).toBeUndefined()
  })

  it('keeps the session usable and names the reason when the keys cannot be read', async () => {
    keys.answer = () => Promise.reject(new Error('network down'))
    const wrapper = mountPage()
    await flushPromises()

    const select = wrapper.find('[data-testid="agent-access-select"]')
    expect(select.findAll('option').map((option) => option.text())).toEqual([
      'My session (all my permissions)',
      'Create a key for the agent...',
    ])
    expect(select.attributes('title')).toContain('network down')
  })
})

describe('exporting a conversation', () => {
  it('is disabled with the reason while no conversation is open', () => {
    const wrapper = mountPage()
    const button = wrapper.find('[data-testid="agent-export"]')
    expect(button.attributes('disabled')).toBeDefined()
    expect(button.attributes('title')).toBe('Open a conversation to export it')
  })
})
