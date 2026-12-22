/**
 * The only module that knows the control plane API key command URLs.
 *
 * Command-oriented HTTP (`/api/v1/control-plane/api-keys/<method>`). A control plane
 * API key lets a user's automation and agents operate the platform through the control
 * plane's API and its MCP endpoint, acting as that user. Every command here needs the
 * privileged permission control-plane-api-keys:write, which a key reaches only when it
 * is named on it, so a leaked key without it cannot make another. An administrator
 * sees and revokes every control plane API key; any other operator sees and revokes
 * their own. Errors are rethrown untouched: the control plane's `detail` is a
 * complete operator-facing sentence the calling component renders through
 * `formatApiError`.
 *
 * The list envelope key is pinned here: a 200 without the array is an exception,
 * never an empty list, so an empty page is always really empty.
 */
import axios from 'axios'

export const CONTROL_PLANE_API_KEYS_COMMAND_PATH = '/api/v1/control-plane/api-keys'

/** Mirrors the control-plane Pydantic `ControlPlaneApiKeyView`: identifying, never usable. */
export interface ControlPlaneApiKeyView {
  control_plane_api_key_id: string
  name: string
  /** The key's first characters; null for a key provided to the deployment as its digest. */
  key_prefix: string | null
  username: string
  /** Whether an encrypted copy of the key is stored for a control plane agent. */
  secret_stored: boolean
  /** Why the signed-in user cannot read this key back; null exactly when they can. */
  secret_unavailable_reason: string | null
  /** Why the signed-in user cannot revoke this key; null exactly when they can. */
  revoke_unavailable_reason: string | null
  created_at: string
  last_used_at: string | null
  revoked_at: string | null
  /** When the key stops working; null when it never expires. */
  expires_at: string | null
  /** True once `expires_at` has passed: the key is refused like a revoked one. */
  expired: boolean
  /** What the key may do within its account's roles: `all-of-account`, or permission
   * names. */
  scopes: string[]
  /** The network ranges the key works from, as CIDR ranges; null when it works from
   * any address. */
  allowed_source_ranges: string[] | null
}

/** The scope of a key that may do everything its account's roles allow. */
export const KEY_SCOPE_ALL_OF_ACCOUNT = 'all-of-account'

/** Mirrors `CreatedControlPlaneApiKey`: a control plane API key with its secret, exactly
 * once. The secret is the whole key (`key`), or, for a two-part key, its second half
 * (`key_second_half`): exactly one of the two is set. */
export interface CreatedControlPlaneApiKey extends ControlPlaneApiKeyView {
  /** The key, shown this one time; null for a two-part key. */
  key: string | null
  /** The second half of a two-part key, shown this one time; null for a key the
   * control plane generated whole. */
  key_second_half: string | null
}

/** Mirrors `CreateControlPlaneApiKeyRequest`. A field left out is left to the control
 * plane's default; `lifetime_days: null` asks for a key that never expires, so a
 * request that gives `lifetime_hours` leaves `lifetime_days` out. */
export interface CreateControlPlaneApiKeyRequest {
  name: string
  /** What the key may do: `all-of-account` and/or permission names. */
  scopes: string[]
  /** Keep an encrypted copy of the key for a control plane agent. */
  store_secret_value?: boolean
  /** How many days the key works; null means it never expires. */
  lifetime_days?: number | null
  /** How many hours the key works. Never together with `lifetime_days`. */
  lifetime_hours?: number
  /** The addresses or ranges the key works from; null means any address. */
  allowed_source_ranges: string[] | null
  /** The digest of the first half an AI agent made itself: asks for a two-part key. */
  agent_key_half_digest?: string
  /** The ticket from the agent access instructions, beside `agent_key_half_digest`. */
  agent_access_ticket?: string
  /** The signed-in person's own password, to confirm that it is them; null when
   * none was entered. */
  password?: string | null
}

/** Mirrors `AgentAccessInstructions`: the text a person gives their AI agent, and
 * when the ticket in it stops working. The text holds no key. */
export interface AgentAccessInstructions {
  instructions_markdown: string
  agent_access_ticket_expires_at: string
}

/** Mirrors `ControlPlaneApiKeyListResponse`. `mcp_endpoint_url` is built by the
 * control plane from the address this page reached it on; null when it had nothing
 * to build it from. */
export interface ControlPlaneApiKeyList {
  control_plane_api_keys: ControlPlaneApiKeyView[]
  mcp_endpoint_url: string | null
  /** The flat view of the same endpoint, one tool per operation. */
  mcp_flat_endpoint_url: string | null
  /** What a new key's name may be, in the control plane's words. */
  name_rule: string | null
  /** The lifetimes the create dialog offers, in days; null is "never expires". */
  lifetime_day_choices: (number | null)[]
  /** The lifetime the create dialog preselects, in days; null when the answer named none. */
  default_lifetime_days: number | null
  /** The account's permissions a key may be given one by one, the privileged ones left out. */
  permission_scope_choices: string[]
  /** The account's privileged permissions, which a key reaches only when named, each
   * with what it opens. */
  privileged_scope_choices: PrivilegedScopeChoice[]
  /** The permissions the "Read only" choice ticks; a subset of
   * `permission_scope_choices`. */
  read_only_scope_choices: string[]
  /** The network address this request came from, as the control plane sees it; null
   * when it cannot tell. */
  request_source_address: string | null
  /** The lifetimes the agent access confirm page offers, in hours. */
  agent_access_lifetime_hour_choices: number[]
  /** The lifetime the agent access confirm page preselects, in hours; null when the
   * answer named none. */
  agent_access_default_lifetime_hours: number | null
  /** The longest a two-part key works without an address limit, in hours; null when
   * the answer named none. */
  agent_access_lifetime_hours_without_address_limit: number | null
}

/** Mirrors `PrivilegedScopeChoice`. */
export interface PrivilegedScopeChoice {
  permission: string
  description: string
}

/** The control plane API keys the signed-in user may see: active ones only, unless
 * `includeRevoked` asks for the revoked ones too. */
export async function listControlPlaneApiKeys(
  includeRevoked: boolean,
): Promise<ControlPlaneApiKeyList> {
  const path = `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/list`
  const response = await axios.get<unknown>(path, { params: { include_revoked: includeRevoked } })
  const data = response.data as Partial<Record<string, unknown>> | null
  const controlPlaneApiKeys = data?.control_plane_api_keys
  if (!Array.isArray(controlPlaneApiKeys)) {
    const bodyKeys =
      typeof data === 'object' && data !== null ? Object.keys(data).join(', ') || 'none' : typeof data
    throw new Error(
      `${path} returned no \`control_plane_api_keys\` array (body keys: ${bodyKeys}), so ` +
        'the control plane API keys cannot be listed',
    )
  }
  const mcpEndpointUrl = data?.mcp_endpoint_url
  const mcpFlatEndpointUrl = data?.mcp_flat_endpoint_url
  return {
    control_plane_api_keys: controlPlaneApiKeys as ControlPlaneApiKeyView[],
    mcp_endpoint_url: typeof mcpEndpointUrl === 'string' ? mcpEndpointUrl : null,
    mcp_flat_endpoint_url: typeof mcpFlatEndpointUrl === 'string' ? mcpFlatEndpointUrl : null,
    name_rule: typeof data?.name_rule === 'string' ? data.name_rule : null,
    lifetime_day_choices: Array.isArray(data?.lifetime_day_choices)
      ? (data.lifetime_day_choices as (number | null)[])
      : [],
    default_lifetime_days:
      typeof data?.default_lifetime_days === 'number' ? data.default_lifetime_days : null,
    permission_scope_choices: Array.isArray(data?.permission_scope_choices)
      ? (data.permission_scope_choices as string[])
      : [],
    privileged_scope_choices: Array.isArray(data?.privileged_scope_choices)
      ? (data.privileged_scope_choices as PrivilegedScopeChoice[])
      : [],
    read_only_scope_choices: Array.isArray(data?.read_only_scope_choices)
      ? (data.read_only_scope_choices as string[])
      : [],
    request_source_address:
      typeof data?.request_source_address === 'string' ? data.request_source_address : null,
    agent_access_lifetime_hour_choices: Array.isArray(data?.agent_access_lifetime_hour_choices)
      ? (data.agent_access_lifetime_hour_choices as number[])
      : [],
    agent_access_default_lifetime_hours:
      typeof data?.agent_access_default_lifetime_hours === 'number'
        ? data.agent_access_default_lifetime_hours
        : null,
    agent_access_lifetime_hours_without_address_limit:
      typeof data?.agent_access_lifetime_hours_without_address_limit === 'number'
        ? data.agent_access_lifetime_hours_without_address_limit
        : null,
  }
}

/** A control plane API key that acts as the signed-in user, as `request` asks for it:
 * a whole key the control plane generates (answered once as `key`), or, with
 * `agent_key_half_digest` and `agent_access_ticket`, a two-part key whose second half
 * is answered once as `key_second_half`. */
export async function createControlPlaneApiKey(
  request: CreateControlPlaneApiKeyRequest,
): Promise<CreatedControlPlaneApiKey> {
  const response = await axios.post<CreatedControlPlaneApiKey>(
    `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/create`,
    request,
  )
  return response.data
}

/** The instructions the signed-in person gives their own AI agent, with a fresh ticket
 * for their account. Calling it changes nothing. */
export async function getAgentAccessInstructions(): Promise<AgentAccessInstructions> {
  const response = await axios.get<AgentAccessInstructions>(
    `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/agent-access-instructions/get`,
  )
  return response.data
}

export async function revokeControlPlaneApiKey(
  controlPlaneApiKeyId: string,
): Promise<ControlPlaneApiKeyView> {
  const response = await axios.post<ControlPlaneApiKeyView>(
    `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/revoke`,
    { control_plane_api_key_id: controlPlaneApiKeyId },
  )
  return response.data
}

/** Mirrors `RevealedControlPlaneApiKey`: one key read back from its stored copy. */
export interface RevealedControlPlaneApiKey {
  name: string
  key: string
}

/** Read the signed-in user's own control plane API key back from its stored copy. */
export async function revealControlPlaneApiKey(
  controlPlaneApiKeyId: string,
): Promise<RevealedControlPlaneApiKey> {
  const response = await axios.post<RevealedControlPlaneApiKey>(
    `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/reveal-key`,
    { control_plane_api_key_id: controlPlaneApiKeyId },
  )
  return response.data
}
