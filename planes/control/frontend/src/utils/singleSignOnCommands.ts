/**
 * The only module that knows the single sign-on settings URLs.
 *
 * `GET` and `PUT /api/config/single-sign-on`, and `POST .../test-connection`. Every
 * one requires an administrator in a signed-in browser session. What is in effect,
 * where each value came from, which login mode can be chosen and why not, and what
 * switching single sign-on off would stop are the control plane's answers; nothing
 * here decides them. Errors are rethrown untouched: the control plane's `detail` is a
 * complete operator-facing sentence.
 */
import axios from 'axios'

export const SINGLE_SIGN_ON_SETTINGS_PATH = '/api/config/single-sign-on'

/** One way a browser may sign in: a password (`local`) or single sign-on (`oidc`). */
export type LoginMethod = 'local' | 'oidc'
export type SettingSource = 'stored' | 'deployment'

/** Mirrors the control plane's `LoginMethodChoice`: one checkbox, and why it cannot
 * change now (null when it can). */
export interface LoginMethodChoice {
  login_method: LoginMethod
  enabled: boolean
  unavailable_reason: string | null
}

/** Mirrors the control plane's `SingleSignOnSettingsView`. The client secret is never
 * sent back; `oidc_client_secret_configured` says whether one is set. */
export interface SingleSignOnSettingsView {
  login_methods: LoginMethod[]
  configured_login_methods: LoginMethod[]
  login_methods_source: SettingSource
  identity_provider_source: SettingSource
  identity_provider_environment_variable: string | null
  oidc_issuer_url: string | null
  oidc_client_id: string | null
  oidc_client_secret_configured: boolean
  oidc_display_name: string | null
  oidc_groups_claim: string | null
  oidc_username_claim: string | null
  oidc_allowed_group: string | null
  oidc_administrator_group: string | null
  oidc_operator_group: string | null
  oidc_viewer_group: string | null
  /** Where a single sign-on account is managed at the identity provider (Account in
   * the user menu); null shows none. */
  oidc_account_url: string | null
  default_display_name: string
  default_groups_claim: string
  default_username_claim: string
  redirect_uri: string | null
  login_method_choices: LoginMethodChoice[]
  force_local_login: boolean
  allow_insecure_http: boolean
  https_unavailable_reason: string | null
  single_sign_on_account_count: number
  single_sign_on_control_plane_api_key_count: number
  /** How long a browser session lasts after its sign-in, in seconds. */
  session_max_age_seconds: number
  session_max_age_source: SettingSource
  /** The value stored here; null means the default applies. */
  stored_session_max_age_seconds: number | null
  default_session_max_age_seconds: number
  minimum_session_max_age_seconds: number
  maximum_session_max_age_seconds: number
}

/** Mirrors `SingleSignOnSettingsUpdate`: an omitted field keeps its value, null clears
 * it, and the client secret is replaced only when given. */
export interface SingleSignOnSettingsUpdate {
  login_methods?: LoginMethod[]
  oidc_issuer_url?: string | null
  oidc_client_id?: string | null
  oidc_client_secret?: string
  oidc_display_name?: string | null
  oidc_groups_claim?: string | null
  oidc_username_claim?: string | null
  oidc_allowed_group?: string | null
  oidc_administrator_group?: string | null
  oidc_operator_group?: string | null
  oidc_viewer_group?: string | null
  oidc_account_url?: string | null
  /** Seconds; null resets it to the default. */
  session_max_age_seconds?: number | null
  confirm_single_sign_on_accounts_stop?: boolean
}

/** Mirrors `SingleSignOnConnectionTestRequest`: the settings to test instead of the
 * stored ones. Nothing is saved; an omitted field is tested with its stored value. It
 * takes no client secret: the test reads only what the identity provider publishes. */
export interface SingleSignOnConnectionTestRequest {
  oidc_issuer_url?: string | null
  oidc_client_id?: string | null
  oidc_groups_claim?: string | null
  oidc_allowed_group?: string | null
  oidc_administrator_group?: string | null
  oidc_operator_group?: string | null
  oidc_viewer_group?: string | null
}

/** Mirrors `ConnectionTestResult`. */
export interface ConnectionTestResult {
  succeeded: boolean
  checks: string[]
  next_step: string | null
}

export async function getSingleSignOnSettings(): Promise<SingleSignOnSettingsView> {
  const response = await axios.get<SingleSignOnSettingsView>(SINGLE_SIGN_ON_SETTINGS_PATH)
  return response.data
}

export async function updateSingleSignOnSettings(
  update: SingleSignOnSettingsUpdate,
): Promise<SingleSignOnSettingsView> {
  const response = await axios.put<SingleSignOnSettingsView>(SINGLE_SIGN_ON_SETTINGS_PATH, update)
  return response.data
}

export async function testSingleSignOnConnection(
  typed: SingleSignOnConnectionTestRequest,
): Promise<ConnectionTestResult> {
  const response = await axios.post<ConnectionTestResult>(
    `${SINGLE_SIGN_ON_SETTINGS_PATH}/test-connection`,
    typed,
  )
  return response.data
}
