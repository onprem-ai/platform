import { beforeEach, describe, expect, it, vi } from 'vitest'
import axios from 'axios'
import {
  createControlPlaneApiKey,
  getAgentAccessInstructions,
  listControlPlaneApiKeys,
} from '@/utils/controlPlaneApiKeyCommands'
import { allOfAccountScopeSelection, scopesOfSelection } from '@/utils/controlPlaneApiKeyForm'

// The control plane API key commands: the paths, the request bodies as the control
// plane names their fields, and the list answer's facts for the two forms.
vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))

beforeEach(() => {
  vi.mocked(axios.get).mockReset()
  vi.mocked(axios.post).mockReset()
})

describe('listControlPlaneApiKeys', () => {
  it('answers the facts of the forms as the control plane sent them', async () => {
    vi.mocked(axios.get).mockResolvedValue({
      data: {
        control_plane_api_keys: [],
        mcp_endpoint_url: 'https://control-plane.example:3443/mcp',
        mcp_flat_endpoint_url: 'https://control-plane.example:3443/mcp/flat',
        name_rule: '___probe___ rule',
        lifetime_day_choices: [7, 30, null],
        default_lifetime_days: 30,
        permission_scope_choices: ['alerts:read', 'models:write'],
        privileged_scope_choices: [],
        read_only_scope_choices: ['alerts:read'],
        request_source_address: '203.0.113.7',
        agent_access_lifetime_hour_choices: [1, 8, 24, 72, 168],
        agent_access_default_lifetime_hours: 8,
        agent_access_lifetime_hours_without_address_limit: 24,
      },
    })

    const list = await listControlPlaneApiKeys(true)

    expect(axios.get).toHaveBeenCalledWith('/api/v1/control-plane/api-keys/list', {
      params: { include_revoked: true },
    })
    expect(list.read_only_scope_choices).toEqual(['alerts:read'])
    expect(list.request_source_address).toBe('203.0.113.7')
    expect(list.agent_access_lifetime_hour_choices).toEqual([1, 8, 24, 72, 168])
    expect(list.agent_access_default_lifetime_hours).toBe(8)
    expect(list.agent_access_lifetime_hours_without_address_limit).toBe(24)
  })

  it('invents no value for a fact the answer does not carry', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { control_plane_api_keys: [] } })

    const list = await listControlPlaneApiKeys(false)

    expect(list.request_source_address).toBeNull()
    expect(list.agent_access_default_lifetime_hours).toBeNull()
    expect(list.agent_access_lifetime_hours_without_address_limit).toBeNull()
    expect(list.agent_access_lifetime_hour_choices).toEqual([])
    expect(list.read_only_scope_choices).toEqual([])
  })

  it('throws for an answer without the list, naming what came back', async () => {
    vi.mocked(axios.get).mockResolvedValue({ data: { keys: [] } })

    await expect(listControlPlaneApiKeys(false)).rejects.toThrow('body keys: keys')
  })
})

describe('createControlPlaneApiKey', () => {
  it('posts the request as given, under the control plane\'s field names', async () => {
    const created = { name: 'agent-___probe___', key: null, key_second_half: 'K7QF2MXD9P' }
    vi.mocked(axios.post).mockResolvedValue({ data: created })
    const request = {
      agent_key_half_digest: 'a'.repeat(64),
      agent_access_ticket: '___probe___-ticket',
      name: 'agent-___probe___',
      scopes: scopesOfSelection(allOfAccountScopeSelection()),
      lifetime_hours: 8,
      allowed_source_ranges: null,
      password: null,
    }

    expect(await createControlPlaneApiKey(request)).toBe(created)
    expect(axios.post).toHaveBeenCalledWith('/api/v1/control-plane/api-keys/create', request)
    expect(request.scopes).toEqual(['all-of-account'])
  })
})

describe('getAgentAccessInstructions', () => {
  it('reads the instructions and when their ticket ends', async () => {
    const instructions = {
      instructions_markdown: '# ___probe___ instructions',
      agent_access_ticket_expires_at: '2026-12-22T10:15:00Z',
    }
    vi.mocked(axios.get).mockResolvedValue({ data: instructions })

    expect(await getAgentAccessInstructions()).toBe(instructions)
    expect(axios.get).toHaveBeenCalledWith(
      '/api/v1/control-plane/api-keys/agent-access-instructions/get',
    )
  })
})
