import type { NavigationGuard } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import { buildLoginPathWithRedirect } from '@/utils/authRedirect'

// Routes are protected unless they explicitly opt out.
declare module 'vue-router' {
  interface RouteMeta {
    public?: boolean
  }
}

export const authenticationGuard: NavigationGuard = async (to) => {
  const authStore = useAuthStore()
  await authStore.ensureInitialized()

  if (authStore.setupRequired) {
    // The recovery page signs in without setup; everything else waits for setup.
    return to.path === '/setup' || to.path === '/recovery' ? true : '/setup'
  }
  if (to.path === '/setup') return authStore.isAuthenticated ? '/' : '/login'

  const routeIsPublic = to.matched.some((record) => record.meta.public === true)
  if (routeIsPublic || authStore.isAuthenticated) return true

  return buildLoginPathWithRedirect(to.fullPath)
}
