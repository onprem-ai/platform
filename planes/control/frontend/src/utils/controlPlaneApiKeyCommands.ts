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
}

/** The scope of a key that may do everything its account's roles allow. */
export const KEY_SCOPE_ALL_OF_ACCOUNT = 'all-of-account'

/** Mirrors `CreatedControlPlaneApiKey`: a control plane API key with its secret, exactly once. */
export interface CreatedControlPlaneApiKey extends ControlPlaneApiKeyView {
  key: string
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
  }
}

/** A control plane API key that acts as the signed-in user; with `storeSecretValue`,
 * the control plane keeps an encrypted copy of it for a control plane agent. It works
 * `lifetimeDays` days from now; null means it never expires. It may do what the
 * user's roles allow and `scopes` name. */
export async function createControlPlaneApiKey(
  name: string,
  storeSecretValue: boolean,
  lifetimeDays: number | null,
  scopes: string[],
): Promise<CreatedControlPlaneApiKey> {
  const response = await axios.post<CreatedControlPlaneApiKey>(
    `${CONTROL_PLANE_API_KEYS_COMMAND_PATH}/create`,
    { name, store_secret_value: storeSecretValue, lifetime_days: lifetimeDays, scopes },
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
