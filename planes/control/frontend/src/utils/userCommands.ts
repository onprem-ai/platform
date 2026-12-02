/**
 * The only module that knows the user command URLs.
 *
 * Command-oriented HTTP (`/api/v1/users/<method>`). An administrator lists every
 * account, people (password and single sign-on) and service accounts, deactivates or
 * reactivates one, adds or removes its roles, and sets its password. Whether each
 * command is available for an account, and why not, is the control plane's answer
 * (`deactivate_unavailable_reason`, `reactivate_unavailable_reason`,
 * `roles_unavailable_reason`, `set_password_unavailable_reason`); nothing here decides
 * it. Those commands require the permission users:write. A person changes their own
 * password with `changeOwnPassword` (users:change-own-password). Errors are rethrown untouched: the control plane's `detail` is a
 * complete operator-facing sentence the calling component shows through
 * `showFailureToast`, which also carries the error report id when there is one.
 *
 * The list envelope keys are pinned here: a 200 without the array is an exception,
 * never an empty list, so an empty table is always really empty.
 */
import axios from 'axios'

export const USERS_COMMAND_PATH = '/api/v1/users'

/** Whether an account belongs to a person or to automation. */
export type AccountKind = 'person' | 'service-account'

/** How an account signs in: a password stored in the control plane, the identity
 * provider, or a service account's control plane API keys. */
export type SignInKind = 'local' | 'oidc' | 'service-account'

/** Mirrors the control-plane `RoleView`: one role, as GET list-roles serves it. */
export interface RoleView {
  /** The role's name: administrator, operator, viewer, error-report-submitter. */
  role: string
  display_name: string
  /** One sentence of what the role allows. */
  description: string
  permissions: string[]
}

/** Mirrors the control-plane Pydantic `UserView`. */
export interface UserView {
  user_id: string
  username: string
  email: string | null
  account_kind: AccountKind
  sign_in_kind: SignInKind
  /** The roles the account holds, in the control plane's order (role names from list-roles). */
  roles: string[]
  /** Why the roles cannot be changed here (single sign-on accounts); null when they can. */
  roles_unavailable_reason: string | null
  is_active: boolean
  created_at: string
  /** Null until the account first signs in with a browser. */
  last_sign_in_at: string | null
  /** Control plane API keys of this account that are not revoked. */
  active_control_plane_api_key_count: number
  /** Why Deactivate is unavailable; null when it is available. */
  deactivate_unavailable_reason: string | null
  /** Why Reactivate is unavailable; null when it is available. */
  reactivate_unavailable_reason: string | null
  /** Whether the account has a password it can sign in with. */
  has_password: boolean
  /** When the password was last set or changed; null while that never happened. */
  password_changed_at: string | null
  /** Why Set password is unavailable; null when it is available. */
  set_password_unavailable_reason: string | null
}

/** Mirrors the control-plane `ChangeOwnPasswordResponse`. */
export interface ChangeOwnPasswordResult {
  user_id: string
  username: string
  password_changed_at: string
}

export async function listUsers(): Promise<UserView[]> {
  const path = `${USERS_COMMAND_PATH}/list`
  const response = await axios.get<unknown>(path)
  const data = response.data as Partial<Record<string, unknown>> | null
  const users = data?.users
  if (!Array.isArray(users)) {
    const bodyKeys =
      typeof data === 'object' && data !== null ? Object.keys(data).join(', ') || 'none' : typeof data
    throw new Error(
      `${path} returned no \`users\` array (body keys: ${bodyKeys}), so the accounts ` +
        'cannot be listed',
    )
  }
  return users as UserView[]
}

export async function deactivateUser(userId: string): Promise<UserView> {
  const response = await axios.post<UserView>(`${USERS_COMMAND_PATH}/deactivate`, {
    user_id: userId,
  })
  return response.data
}

export async function reactivateUser(userId: string): Promise<UserView> {
  const response = await axios.post<UserView>(`${USERS_COMMAND_PATH}/reactivate`, {
    user_id: userId,
  })
  return response.data
}

export async function listRoles(): Promise<RoleView[]> {
  const rolesPath = `${USERS_COMMAND_PATH}/list-roles`
  const response = await axios.get<unknown>(rolesPath)
  const data = response.data as Partial<Record<string, unknown>> | null
  const roles = data?.roles
  if (!Array.isArray(roles)) {
    const bodyKeys =
      typeof data === 'object' && data !== null ? Object.keys(data).join(', ') || 'none' : typeof data
    throw new Error(
      `${rolesPath} returned no \`roles\` array (body keys: ${bodyKeys}), so the roles ` +
        'cannot be listed',
    )
  }
  return roles as RoleView[]
}

/** Adds a role to an account; adding a role it already holds changes nothing. */
export async function addUserRole(userId: string, role: string): Promise<UserView> {
  const response = await axios.post<UserView>(`${USERS_COMMAND_PATH}/add-role`, {
    user_id: userId,
    role,
  })
  return response.data
}

/** Removes a role from an account; removing a role it does not hold changes nothing.
 * The control plane refuses (409, with its reason) removing the account's only role,
 * Administrator from yourself or from the only active administrator, and any change
 * to a single sign-on account. */
export async function removeUserRole(userId: string, role: string): Promise<UserView> {
  const response = await axios.post<UserView>(`${USERS_COMMAND_PATH}/remove-role`, {
    user_id: userId,
    role,
  })
  return response.data
}

/** Sets another local account's password (or its first one). The control plane signs
 * out every browser session of the account, and refuses (409, with its reason) a single
 * sign-on account, a service account and your own account. */
export async function setUserPassword(userId: string, newPassword: string): Promise<UserView> {
  const response = await axios.post<UserView>(`${USERS_COMMAND_PATH}/set-password`, {
    user_id: userId,
    new_password: newPassword,
  })
  return response.data
}

/** Changes the signed-in account's own password. `currentPassword` is null only for an
 * account without a password yet. The control plane signs out every other browser
 * session of the account; this one stays signed in. A wrong current password is a 403
 * with the reason, not the end of the session. */
export async function changeOwnPassword(
  currentPassword: string | null,
  newPassword: string,
): Promise<ChangeOwnPasswordResult> {
  const response = await axios.post<ChangeOwnPasswordResult>(
    `${USERS_COMMAND_PATH}/change-own-password`,
    { current_password: currentPassword, new_password: newPassword },
  )
  return response.data
}
