import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, RouterLinkStub, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import NetworkSettingsCard from '@/components/NetworkSettingsCard.vue'
import type { MachineNetworkSettings, NetworkSettingsChange } from '@/utils/networkSettings'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

const authState = { permissions: ['settings:write'], can: (name: string) => authState.permissions.includes(name) }
vi.mock('@/stores/auth', () => ({ useAuthStore: () => authState }))

const FIRST = '4cbf4a5d-0000-4000-8000-000000000001'
const SECOND = '4cbf4a5d-0000-4000-8000-000000000002'
const CHANGE_ID = '4cbf4a5d-0000-4000-8000-0000000000c1'

function machineOf(overrides: Partial<MachineNetworkSettings> = {}): MachineNetworkSettings {
  return {
    control_plane_node_id: FIRST,
    hostname: 'cp-1',
    lan_addresses: ['192.0.2.20'],
    in_effect: {
      api_address: null,
      api_https_port: 443,
      api_tls_mode: 'https-only',
      api_http_port: null,
      node_connect_address: null,
      node_connect_https_port: 443,
      admin_address: null,
      admin_https_port: 3443,
    },
    in_config_file: {
      api_address: null,
      api_https_port: 443,
      api_tls_mode: null,
      api_http_port: null,
      node_connect_address: null,
      node_connect_https_port: null,
      admin_address: null,
      admin_https_port: null,
    },
    edits_not_applied: [],
    previous_admin_https_port: null,
    previous_node_connect_https_port: null,
    transition: null,
    changes_unavailable_reason: null,
    last_change: null,
    ...overrides,
  }
}

function changeOf(overrides: Partial<NetworkSettingsChange> = {}): NetworkSettingsChange {
  return {
    change_id: CHANGE_ID,
    state: 'applying',
    settings: ['API_HTTPS_PORT=8443'],
    message: null,
    error_report_id: null,
    requested_at: '2026-11-05T12:00:00+00:00',
    ended_at: null,
    ...overrides,
  }
}

function answers(...machines: MachineNetworkSettings[]): void {
  vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_machines: machines } })
}

let wrapper: VueWrapper | null = null

async function mountCard(): Promise<VueWrapper> {
  wrapper = mount(NetworkSettingsCard, {
    attachTo: document.body,
    global: { stubs: { RouterLink: RouterLinkStub } },
  })
  await flushPromises()
  return wrapper
}

function inPage<T extends HTMLElement>(testId: string): T {
  const element = document.body.querySelector<T>(`[data-testid="${testId}"]`)
  if (element === null) throw new Error(`no element ${testId}`)
  return element
}

async function type(testId: string, value: string): Promise<void> {
  const field = inPage<HTMLInputElement>(testId)
  field.value = value
  field.dispatchEvent(new Event(field.tagName === 'SELECT' ? 'change' : 'input'))
  await flushPromises()
}

async function openDialog(card: VueWrapper): Promise<void> {
  await card.get('[data-testid="network-settings-change"]').trigger('click')
  await flushPromises()
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] })
  authState.permissions = ['settings:write']
  vi.mocked(axios.get).mockReset()
  vi.mocked(axios.post).mockReset()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  vi.useRealTimers()
})

describe('NetworkSettingsCard', () => {
  it('shows a spinner and no value until the control plane answers', async () => {
    vi.mocked(axios.get).mockReturnValue(new Promise(() => {}) as never)
    const card = await mountCard()
    expect(card.find('[data-testid="network-settings-loading"]').exists()).toBe(true)
    expect(card.text()).not.toContain('N/A')
  })

  it('shows what each machine runs with, and draws every fact', async () => {
    answers(machineOf({ edits_not_applied: ['API_HTTPS_PORT', 'LOGIN_METHODS'], previous_admin_https_port: 9443 }))
    const card = await mountCard()
    expect(card.get('[data-testid="network-setting-api_https_port"]').text()).toBe('443')
    expect(card.get('[data-testid="network-setting-api_address"]').text()).toBe('N/A')
    expect(card.get('[data-testid="network-setting-api_tls_mode"]').text()).toBe('HTTPS only')
    expect(card.get('[data-testid="network-settings-edits-not-applied"]').text()).toBe('API_HTTPS_PORT, LOGIN_METHODS')
    expect(card.get('[data-testid="network-settings-previous-admin-port"]').text()).toBe('9443')
    expect(card.get('[data-testid="network-settings-previous-node-port"]').text()).toBe('N/A')
    expect(card.get('[data-testid="network-settings-transition"]').text()).toBe('Nothing')
  })

  it('shows every step of a transition, and reads again until nothing moves', async () => {
    const transition: MachineNetworkSettings['transition'] = {
      steps: [
        {
          step: 'move-inference-nodes', state: 'in-progress',
          now: '1 of 2 inference nodes reach 192.0.2.20:8443', target: '2 of 2',
          waits_for: ['gpu-b: offline, no contact since 2026-11-05 11:00:00 UTC'],
          ends_by: null, what_to_do: 'Start each inference node that is offline.',
        },
        {
          step: 'close-previous-node-port', state: 'waiting', now: 'port 443 open', target: 'port 443 closed',
          waits_for: ['move-inference-nodes'], ends_by: null, what_to_do: null,
        },
      ],
    }
    answers(machineOf({ transition, previous_node_connect_https_port: 443 }))
    const card = await mountCard()
    const move = card.get('[data-testid="network-transition-move-inference-nodes"]').text()
    for (const fact of ['In progress', '1 of 2 inference nodes reach 192.0.2.20:8443', 'Target: 2 of 2', 'gpu-b: offline', 'Start each inference node'])
      expect(move).toContain(fact)
    // The step it waits for is named as people read it.
    const close = card.get('[data-testid="network-transition-close-previous-node-port"]').text()
    expect(close).toContain('Waiting')
    expect(close).toContain('Move the inference nodes')
    expect(close).not.toContain('move-inference-nodes')

    answers(machineOf())
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(card.get('[data-testid="network-settings-transition"]').text()).toBe('Nothing')
    await vi.advanceTimersByTimeAsync(5000)
    expect(axios.get).toHaveBeenCalledTimes(2)
  })

  it.each([
    ['the account may not change settings', () => { authState.permissions = [] }, {}, 'settings:write'],
    ['the machine cannot make a change', () => {}, { changes_unavailable_reason: 'cp-1 has no config file.' }, 'cp-1 has no config file.'],
    ['a change is in progress', () => {}, { last_change: changeOf() }, 'in progress'],
  ])('disables the change and says why when %s', async (_name, arrange, overrides, reason) => {
    arrange()
    answers(machineOf(overrides))
    const card = await mountCard()
    expect(card.get('[data-testid="network-settings-change"]').attributes('disabled')).toBeDefined()
    expect(card.get('[data-testid="network-settings-change-why"]').attributes('aria-label')).toContain(reason)
  })

  it('shows why a change did not work, with its error report', async () => {
    answers(machineOf({
      last_change: changeOf({
        state: 'taken-back',
        message: 'The settings were not changed.\nCause:   port 8443 is used by nginx',
        error_report_id: 'report-1',
        ended_at: '2026-11-05T12:01:00+00:00',
      }),
    }))
    const card = await mountCard()
    expect(card.get('[data-testid="network-settings-last-change-state"]').text()).toContain('taken back')
    expect(card.get('[data-testid="network-settings-last-change-message"]').text()).toContain('port 8443 is used by nginx')
    expect(card.get('[data-testid="api-failure-error-report"]').text()).toContain('report-1')
  })

  it('waits through the restart and says when the change ended', async () => {
    answers(machineOf({ last_change: changeOf() }))
    const card = await mountCard()

    vi.mocked(axios.get).mockRejectedValue(new Error('Network Error'))
    await vi.advanceTimersByTimeAsync(2000)
    expect(card.find('[data-testid="network-settings-restarting"]').exists()).toBe(true)
    expect(card.find('[data-testid="network-settings-error"]').exists()).toBe(false)
    expect(card.emitted('changed')).toBeUndefined()

    answers(machineOf({ last_change: changeOf({ state: 'applied', ended_at: '2026-11-05T12:01:00+00:00' }) }))
    await vi.advanceTimersByTimeAsync(2000)
    expect(card.find('[data-testid="network-settings-restarting"]').exists()).toBe(false)
    expect(card.get('[data-testid="network-settings-last-change-state"]').text()).toBe('Applied')
    expect(card.emitted('changed')).toHaveLength(1)
  })

  it('shows a silence that lasts longer than a restart can as the failure it is', async () => {
    answers(machineOf({ last_change: changeOf() }))
    const card = await mountCard()
    vi.mocked(axios.get).mockRejectedValue(new Error('Network Error'))
    await vi.advanceTimersByTimeAsync(23 * 60 * 1000)
    expect(card.find('[data-testid="network-settings-restarting"]').exists()).toBe(false)
    expect(card.get('[data-testid="network-settings-error"]').text()).toContain('Network Error')
  })
})

describe('NetworkSettingsDialog', () => {
  it('sends only what was edited, and an emptied field as the default', async () => {
    answers(machineOf(), machineOf({ control_plane_node_id: SECOND, hostname: 'cp-2' }))
    vi.mocked(axios.post).mockResolvedValue({
      data: {
        control_plane_machines: [{ control_plane_node_id: FIRST, hostname: 'cp-1', change: changeOf({ state: 'requested' }) }],
        control_plane_url_after_change: 'https://192.0.2.20:9443',
        notes: ['Add the new redirect URI.'],
      },
    })
    const card = await mountCard()
    await openDialog(card)
    expect(inPage<HTMLButtonElement>('network-settings-save').disabled).toBe(true)

    await type('network-setting-field-admin_https_port', '9443')
    await type('network-setting-field-api_https_port', '')
    inPage(`network-settings-machine-${SECOND}`).click()
    await flushPromises()
    inPage('network-settings-save').click()
    await flushPromises()

    expect(axios.post).toHaveBeenCalledWith('/api/config/network-settings/change', {
      control_plane_node_ids: [FIRST, SECOND],
      settings: { admin_https_port: '9443', api_https_port: null },
      also_apply_edits: [],
    })
    const requested = inPage('network-settings-requested').textContent ?? ''
    expect(requested).toContain('Waits for the machine')
    expect(requested).toContain('Add the new redirect URI.')
    expect(inPage<HTMLAnchorElement>('network-settings-new-url').href).toBe('https://192.0.2.20:9443/')
  })

  it('asks before it applies edits somebody else made in the file', async () => {
    answers(machineOf({ edits_not_applied: ['LOGIN_METHODS'] }))
    vi.mocked(axios.post).mockResolvedValue({
      data: { control_plane_machines: [], control_plane_url_after_change: null, notes: [] },
    })
    await openDialog(await mountCard())
    await type('network-setting-field-api_https_port', '8443')
    expect(inPage('network-settings-edits').textContent).toContain('LOGIN_METHODS')
    expect(inPage<HTMLButtonElement>('network-settings-save').disabled).toBe(true)

    inPage('network-settings-also-apply-edits').click()
    await flushPromises()
    inPage('network-settings-save').click()
    await flushPromises()
    expect(vi.mocked(axios.post).mock.calls[0]?.[1]).toMatchObject({ also_apply_edits: ['LOGIN_METHODS'] })
  })

  it('keeps what was typed when the control plane refuses, and shows why', async () => {
    answers(machineOf())
    vi.mocked(axios.post).mockRejectedValue({
      response: { status: 409, data: { detail: 'Another change is in progress.', error_report_id: 'report-2' } },
    })
    await openDialog(await mountCard())
    await type('network-setting-field-api_https_port', '8443')
    inPage('network-settings-save').click()
    await flushPromises()
    expect(inPage('network-settings-change-error').textContent).toContain('Another change is in progress.')
    expect(inPage('network-settings-change-error').textContent).toContain('report-2')
    expect(inPage<HTMLInputElement>('network-setting-field-api_https_port').value).toBe('8443')
  })
})
