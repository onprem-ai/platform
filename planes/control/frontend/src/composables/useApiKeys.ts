/**
 * The API gateway key lifecycle, against the control-plane commands that own it.
 *
 * The secret appears in exactly two places, both deliberate: the response of create
 * or regenerate (held by the caller long enough to show it once), and the response
 * of reveal-secret, an administrator's explicit per-key act on a key whose maker
 * opted in to a stored copy. Every list carries only the digest's display prefix
 * and the `secret_stored` boolean -- a list that returned secrets would make every
 * operator who can read the page able to use every key, which is the boundary the
 * digest exists to prevent, and the boolean is usable by nobody.
 */

import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api/v1/api-gateway/keys'

/** One API gateway key as any list shows it: identifying, never usable. */
export interface ApiGatewayKeyView {
  api_gateway_key_id: string
  name: string
  key_prefix: string
  created_at: string
  created_by_username: string
  revoked_at: string | null
  /** Whether an encrypted copy of the secret exists -- the "stored" cell. */
  secret_stored: boolean
  /** Why the signed-in user cannot read this key back; `null` exactly when they can.
   * Show Key is disabled with this reason. */
  secret_unavailable_reason: string | null
  /** Why the signed-in user cannot regenerate this key; `null` exactly when they can. */
  regenerate_unavailable_reason: string | null
  /** Why the signed-in user cannot revoke this key; `null` exactly when they can. */
  revoke_unavailable_reason: string | null
  /** When a request with this key last reached an engine, as the metrics store
   * recorded it; `null` when none was counted or usage could not be read. */
  last_used_at: string | null
  /** The tokens the engines reported for this key's requests; `null` when none
   * were counted or usage could not be read. */
  total_tokens: number | null
}

/** A key together with its secret, exactly once (create/regenerate). */
export interface CreatedApiGatewayKey extends ApiGatewayKeyView {
  key: string
}

/** What reveal-secret answers: the name, to confirm which key, and the secret. */
export interface RevealedApiGatewayKeySecret {
  name: string
  key: string
}

interface ApiGatewayKeyListResponse {
  api_gateway_keys: ApiGatewayKeyView[]
}

/** Which keys the list carries beyond the active operator keys it always holds. */
export interface ApiGatewayKeyListFilter {
  /** Revoked keys too. */
  includeRevoked: boolean
  /** The control plane's own service keys too (the ones the system user created). */
  includeSystem: boolean
}

/** `filter` is what every fetch asks for; the list page changes it from its menu, and
 * the key pickers ask for the system keys, whose stored copies they offer. */
export function useApiKeys(
  filter: Ref<ApiGatewayKeyListFilter> = ref({ includeRevoked: false, includeSystem: false }),
) {
  const apiKeys: Ref<ApiGatewayKeyView[]> = ref([])
  const loading = ref(false)
  const error: Ref<string | null> = ref(null)

  const fetchApiKeys = async (): Promise<void> => {
    loading.value = true
    error.value = null
    try {
      const response = await axios.get<ApiGatewayKeyListResponse>(`${API_BASE}/list`, {
        params: {
          include_revoked: filter.value.includeRevoked,
          include_system: filter.value.includeSystem,
        },
      })
      apiKeys.value = response.data.api_gateway_keys
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch API gateway keys:', err)
    } finally {
      loading.value = false
    }
  }

  const createApiKey = async (
    name: string,
    storeSecretValue = false,
  ): Promise<CreatedApiGatewayKey> => {
    error.value = null
    try {
      const response = await axios.post<CreatedApiGatewayKey>(`${API_BASE}/create`, {
        name,
        store_secret_value: storeSecretValue,
      })
      await fetchApiKeys()
      return response.data
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      throw err
    }
  }

  const revokeApiKey = async (apiGatewayKeyId: string): Promise<void> => {
    error.value = null
    try {
      await axios.post(`${API_BASE}/revoke`, { api_gateway_key_id: apiGatewayKeyId })
      await fetchApiKeys()
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      throw err
    }
  }

  const regenerateApiKey = async (
    apiGatewayKeyId: string,
    storeSecretValue?: boolean,
  ): Promise<CreatedApiGatewayKey> => {
    error.value = null
    try {
      const response = await axios.post<CreatedApiGatewayKey>(`${API_BASE}/regenerate`, {
        api_gateway_key_id: apiGatewayKeyId,
        // Unset keeps the key's current storage choice; the dialog always sends
        // its switch, which starts on the key's current state.
        ...(storeSecretValue !== undefined && { store_secret_value: storeSecretValue }),
      })
      await fetchApiKeys()
      return response.data
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      throw err
    }
  }

  /**
   * The stored copy of one key's secret, by an administrator's explicit act.
   * Refused (409) for revoked keys, keys without a stored copy, and a copy the
   * control plane cannot decrypt -- each with the actionable reason.
   */
  const revealApiSecret = async (apiGatewayKeyId: string): Promise<RevealedApiGatewayKeySecret> => {
    error.value = null
    try {
      const response = await axios.post<RevealedApiGatewayKeySecret>(
        `${API_BASE}/reveal-secret`,
        { api_gateway_key_id: apiGatewayKeyId },
      )
      return response.data
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      throw err
    }
  }

  return {
    apiKeys,
    loading,
    error,
    fetchApiKeys,
    createApiKey,
    revokeApiKey,
    regenerateApiKey,
    revealApiSecret,
  }
}
