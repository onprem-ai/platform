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

// Single source of truth for the login URL shape, used by both the reactive
// 401/socket redirect below and the router's authentication guard
// (router/authentication-guard.ts). Keeps the redirect query param format
// from diverging between the two enforcement paths (issue #331).
export function buildLoginPathWithRedirect(intendedPath: string): string {
  const redirectParam = intendedPath !== '/'
    ? `?redirect=${encodeURIComponent(intendedPath)}`
    : ''
  return `/login${redirectParam}`
}

export function redirectToLogin(): void {
  const currentPath = globalThis.location.pathname + globalThis.location.search
  if (currentPath.startsWith('/login')) return

  globalThis.location.href = buildLoginPathWithRedirect(currentPath)
}
