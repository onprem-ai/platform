import { defineStore } from 'pinia'
import axios from 'axios'
import { redirectToLogin } from '@/utils/authRedirect'
import { createDeferred, type Deferred } from '@/utils/deferred'

interface LoginCredentials {
  username: string
  password: string
}

/** What a recovery link does (POST /api/auth/recovery/check). */
export interface RecoveryLinkView {
  username: string
  recovery_action: 'set-password' | 'sign-in'
}

/** Mirrors the control plane's `SingleSignOnStatus`: what the login page draws for
 * single sign-on, decided by the control plane. */
export interface SingleSignOnStatus {
  /** The ways a browser may sign in; without `local` the page draws no password form. */
  login_methods: ('local' | 'oidc')[]
  display_name: string
  available: boolean
  unavailable_reason: string | null
  /** True when a browser without a session goes straight to the identity provider. */
  redirect_to_identity_provider: boolean
  /** The sentence for each code a failed single sign-on returns with. */
  error_messages: Record<string, string>
}

/** Mirrors the control plane's `AccountRecovery`: the commands the login page's
 * "Forgot your password?" dialog shows. Commands only, never a secret. */
export interface AccountRecovery {
  status_command: string
  sign_in_link_command: string
  create_administrator_command: string
}

interface AuthStatus {
  setup_required: boolean
  authenticated: boolean
  user: User | null
  single_sign_on: SingleSignOnStatus
  account_recovery: AccountRecovery
  /** Where the signed-in single sign-on account is managed at the identity provider;
   * null for a password account, or when none is set. */
  account_management_url: string | null
}

export interface User {
  username: string
  email: string | null
  /** The roles the account holds: administrator, operator, viewer,
   * error-report-submitter. */
  roles: string[]
  /** What the account may do, computed by the control plane from its roles
   * (control_plane.permissions). The page enables controls from this list and holds
   * no table of its own; the control plane checks every request regardless. */
  permissions: string[]
  /** Whether the account has a password: Change my password asks for the current one
   * only when it does. */
  has_password: boolean
  /** Why this account may not change its own password (single sign-on, a service
   * account, no permission); null when it may. Decided by the control plane. */
  change_own_password_unavailable_reason: string | null
}

// Single-flight promise so concurrent callers of ensureInitialized() (app
// bootstrap in main.ts and the router authentication guard) share one
// /api/auth/me request instead of firing duplicates on startup.
let fetchUserInFlight: Promise<void> | null = null

// The authentication gate. Everything that needs a session (the Socket.IO connection,
// requests made outside a routed page) awaits `whenAuthenticated()` instead of racing
// the status fetch. The gate resolves with the user once a session exists and stays
// pending while the login page is shown; losing the session (logout, HTTP 401, a
// refused socket) replaces it with a fresh pending gate so consumers wait again.
let sessionGate: Deferred<User> = createDeferred<User>()

export const useAuthStore = defineStore('auth', {
  state: () => ({
    user: null as User | null,
    loading: false,
    initialized: false,
    setupRequired: false,
    singleSignOn: null as SingleSignOnStatus | null,
    accountRecovery: null as AccountRecovery | null,
    accountManagementUrl: null as string | null,
  }),

  getters: {
    isAuthenticated: (state) => state.user !== null,
    /** Whether the signed-in account holds a permission, such as
     * 'inference-services:write'. False until the account is known. */
    can: (state) => (permission: string): boolean =>
      state.user?.permissions.includes(permission) ?? false,
  },

  actions: {
    async fetchUser() {
      this.loading = true
      try {
        const { data } = await axios.get<AuthStatus>('/api/auth/status')
        this.setupRequired = data.setup_required
        this.singleSignOn = data.single_sign_on ?? null
        this.accountRecovery = data.account_recovery ?? null
        this.accountManagementUrl = data.account_management_url ?? null
        if (data.user) {
          this.resolveSession(data.user)
        } else {
          this.user = null
        }
      } catch {
        this.user = null
        this.setupRequired = false
      } finally {
        this.loading = false
        this.initialized = true
      }
    },

    // Resolves once the initial auth state is known. The router guard awaits
    // this before deciding, otherwise a hard reload of a protected page would
    // bounce authenticated users to /login before /api/auth/me returns.
    async ensureInitialized(): Promise<void> {
      if (this.initialized) return
      fetchUserInFlight ??= this.fetchUser().finally(() => {
        fetchUserInFlight = null
      })
      await fetchUserInFlight
    },

    // Resolves with the user as soon as a session exists; pending while the login page
    // is shown. Never awaited on the login path itself (status fetch, login, setup).
    whenAuthenticated(): Promise<User> {
      void this.ensureInitialized()
      return sessionGate.promise
    },

    resolveSession(user: User) {
      this.user = user
      sessionGate.resolve(user)
    },

    // The session is gone: logout, an HTTP 401, or a socket connection refused as
    // unauthenticated. Consumers awaiting the gate wait for the next login; the
    // reason is logged so a surprise logout is debuggable.
    invalidateSession(reason: string) {
      console.warn(`[auth] session invalidated: ${reason}`)
      this.user = null
      this.accountManagementUrl = null
      if (sessionGate.settled) {
        sessionGate = createDeferred<User>()
      }
      redirectToLogin()
    },

    async login(credentials: LoginCredentials) {
      const { data } = await axios.post<User>('/api/auth/login', credentials)
      // A password account is managed here: no account management link.
      this.accountManagementUrl = null
      this.setupRequired = false
      this.initialized = true
      this.resolveSession(data)
    },

    async setup(credentials: LoginCredentials) {
      const { data } = await axios.post<User>('/api/auth/setup', credentials)
      this.setupRequired = false
      this.initialized = true
      this.resolveSession(data)
    },

    /** What a recovery link does, read without using it. */
    async checkRecoveryLink(token: string): Promise<RecoveryLinkView> {
      const { data } = await axios.post<RecoveryLinkView>('/api/auth/recovery/check', { token })
      return data
    },

    /** Set a local account's new password with a recovery link; signs nobody in. */
    async recoverySetPassword(token: string, newPassword: string): Promise<void> {
      await axios.post('/api/auth/recovery/set-password', { token, new_password: newPassword })
    },

    async recoverySignIn(token: string) {
      const { data } = await axios.post<User>('/api/auth/recovery/sign-in', { token })
      this.setupRequired = false
      this.initialized = true
      this.resolveSession(data)
    },

    // The control plane says where the browser goes next: the identity provider's
    // sign-out page (which comes back to /signed-out), or /signed-out itself. A failed
    // call still leaves this page, to /signed-out, never back to the login page,
    // which in single-sign-on-only mode would sign the person straight back in.
    async logout() {
      let nextLocation = '/signed-out'
      try {
        const { data } = await axios.post<{ next_location: string }>('/api/auth/logout')
        nextLocation = data.next_location
      } finally {
        this.user = null
        this.accountManagementUrl = null
        if (sessionGate.settled) {
          sessionGate = createDeferred<User>()
        }
        globalThis.location.href = nextLocation
      }
    },
  },
})
