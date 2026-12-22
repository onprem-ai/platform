// Auth-failure messages emitted by the Socket.IO connect handler
// (see app/backend/app/socketio_server.py, connect event).
const SOCKET_AUTH_ERROR_MESSAGES = [
  'Not authenticated',
  'Token expired',
  'Token refresh failed',
  'Invalid token',
]

export function isAuthError(message: string): boolean {
  return SOCKET_AUTH_ERROR_MESSAGES.includes(message)
}

/** The one sessionStorage entry that holds a sign-in target's fragment. */
const KEPT_FRAGMENT_STORAGE_KEY = 'onprem-ai:sign-in-target-fragment'

interface KeptFragment {
  /** The target without its fragment: path and query. */
  path: string
  /** The fragment, with its leading '#'. */
  fragment: string
}

/** Keep the fragment of the latest sign-in target, or clear the entry when that
 * target has none: the entry always belongs to the latest target only. */
function keepFragment(kept: KeptFragment | null): void {
  try {
    if (kept === null) sessionStorage.removeItem(KEPT_FRAGMENT_STORAGE_KEY)
    else sessionStorage.setItem(KEPT_FRAGMENT_STORAGE_KEY, JSON.stringify(kept))
  } catch (error: unknown) {
    // Nothing is thrown on purpose: a browser that refuses sessionStorage (blocked
    // site data, a full quota) must still reach the login page. The sign-in then comes
    // back without the fragment, and the page that needed it says what is missing.
    console.warn('The sign-in target\'s fragment could not be kept in sessionStorage:', error)
  }
}

/**
 * The fragment kept for `path` (path and query, without a fragment) when the browser
 * was sent to sign in, with its leading '#', or null when none is kept for it. One
 * use: the entry is removed whenever it is read, also when it belongs to another path
 * or cannot be parsed.
 */
export function takeKeptFragment(path: string): string | null {
  let stored: string | null
  try {
    stored = sessionStorage.getItem(KEPT_FRAGMENT_STORAGE_KEY)
    if (stored !== null) sessionStorage.removeItem(KEPT_FRAGMENT_STORAGE_KEY)
  } catch {
    // A probe, not a swallowed error: a browser that refuses sessionStorage has kept
    // nothing, and "nothing kept" is the answer.
    return null
  }
  if (stored === null) return null
  let kept: unknown
  try {
    kept = JSON.parse(stored)
  } catch {
    // An entry this code did not write (or a damaged one) holds no fragment to use;
    // it is already removed above.
    return null
  }
  if (typeof kept !== 'object' || kept === null) return null
  const { path: keptPath, fragment } = kept as Partial<Record<keyof KeptFragment, unknown>>
  if (keptPath !== path || typeof fragment !== 'string' || !fragment.startsWith('#')) return null
  return fragment
}

// Single source of truth for the login URL shape, used by both the reactive
// 401/socket redirect below and the router's authentication guard
// (router/authentication-guard.ts). Keeps the redirect query param format
// from diverging between the two enforcement paths (issue #331).
//
// A fragment never goes into the redirect parameter: a fragment is the part of an
// address a browser never sends, and the redirect parameter is sent (to the login
// page on a reload, and to single sign-on as return_to). It is kept in this tab's
// sessionStorage instead, and the page it belongs to takes it back with
// `takeKeptFragment` after the sign-in (the agent access confirm page).
export function buildLoginPathWithRedirect(intendedPath: string): string {
  const fragmentStart = intendedPath.indexOf('#')
  const path = fragmentStart === -1 ? intendedPath : intendedPath.slice(0, fragmentStart)
  const fragment = fragmentStart === -1 ? '' : intendedPath.slice(fragmentStart)
  keepFragment(fragment.length > 1 ? { path, fragment } : null)
  const redirectParam = path !== '/'
    ? `?redirect=${encodeURIComponent(path)}`
    : ''
  return `/login${redirectParam}`
}

export function redirectToLogin(): void {
  if (globalThis.location.pathname.startsWith('/login')) return

  // The fragment too: the builder keeps it in the browser and out of the address.
  globalThis.location.href = buildLoginPathWithRedirect(
    globalThis.location.pathname + globalThis.location.search + globalThis.location.hash,
  )
}
