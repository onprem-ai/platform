<template>
  <ConfigProvider :scroll-body="false">
  <TooltipProvider :delay-duration="300">
  <!-- The icon-only width is 1rem wider than the library default: the menu's
       groups are padded 1rem from the edge (AppSidebar), not 0.5rem. -->
  <SidebarProvider :style="{ '--sidebar-width-icon': '4rem' }">
    <!-- The navigation menu: shown to a signed-in account, like the menu it replaced. -->
    <AppSidebar
      v-if="showSidebar"
      :alert-badge="alertBadge"
      :alert-badge-class="alertBadgeClass"
      :alert-badge-title="alertBadgeTitle"
    />
    <!-- Transparent: the page shows the body background (the grid in dark mode). -->
    <SidebarInset class="min-w-0 bg-transparent">
      <!-- On a narrow screen the menu is a sheet: this bar opens it. -->
      <div v-if="showSidebar" class="flex items-center gap-2 px-4 pt-4 md:hidden print:hidden">
        <SidebarTrigger class="h-9 w-9" />
      </div>
      <!-- Main content: flex-1 to fill available space -->
      <div :class="[
        'flex-1 relative z-[1]',
        isLoginPage ? 'flex items-center justify-center' : 'max-w-7xl mx-auto px-4 sm:px-6 lg:px-8 py-8 w-full'
      ]">
        <RouterView v-slot="{ Component }">
          <!-- A page whose render fails shows its error report in its place; moving to
               another page clears it (its page-key prop). The boundary sits outside the
               KeepAlive and is never re-created on navigation: a boundary keyed by the
               page would destroy the KeepAlive with it, and every cached page with it. -->
          <PageErrorBoundary :page-key="String($route.meta.pageKey ?? $route.name ?? $route.path)">
            <Transition name="page-enter" appear>
              <!-- Keyed by route name, not path: path includes params, and a
                   path key would destroy/remount the page (replaying the enter
                   transition and wiping page state) on param-only navigation
                   like /devops-agent/chat/:threadId. Routes that are views of one
                   page share a `meta.pageKey`, so switching between them keeps the
                   page mounted. Pages react to param
                   changes with their own watchers instead. The KeepAlive is
                   scoped via :include so only the pages it names stay
                   mounted (cached) across navigation -- returning to one is
                   instant and it resumes its live status via its own
                   onActivated hook. -->
              <KeepAlive :include="cachedPageNames">
                <component :is="Component" :key="$route.meta.pageKey ?? $route.name ?? $route.path" />
              </KeepAlive>
            </Transition>
          </PageErrorBoundary>
        </RouterView>
      </div>
    </SidebarInset>

    <Toaster richColors position="top-right" :theme="isDark ? 'dark' : 'light'" />
  </SidebarProvider>
  </TooltipProvider>
  </ConfigProvider>
</template>

<script setup lang="ts">
import { computed, onMounted, watch } from 'vue'
import { useRoute, RouterView } from 'vue-router'
import PageErrorBoundary from '@/components/PageErrorBoundary.vue'
import { RouteNames } from '@/router/route-names'
import { ConfigProvider } from 'reka-ui'
import { TooltipProvider } from '@/components/ui/tooltip'
import { Toaster } from '@/components/ui/sonner'
import 'vue-sonner/style.css'
import { SidebarProvider, SidebarInset, SidebarTrigger } from '@/components/ui/sidebar'
import AppSidebar from '@/components/AppSidebar.vue'
import { useAuthStore } from '@/stores'
import { useTheme } from '@/composables/useTheme'
import { useLiveStatsStore } from '@/stores/liveStats'

const authStore = useAuthStore()
// Create the live-stats store with the app so its Socket.IO lifecycle follows the
// authentication gate from the first render, not from the first page that subscribes.
const liveStats = useLiveStatsStore()

// The navigation bar's alert count: subscribed exactly while authenticated,
// through the store's own refcount (0 -> 1 on login, 1 -> 0 on logout). The
// App is mounted on the login page too, where the socket would be refused,
// so the subscription follows the auth state instead of the mount.
watch(
  () => authStore.isAuthenticated,
  authenticated => {
    if (authenticated) liveStats.subscribe('alerts_summary')
    else liveStats.unsubscribe('alerts_summary')
  },
  { immediate: true },
)

// The badge the bar shows: the alert rules with an active error, white whatever the
// severity (the tooltip names it). An unreachable evaluation
// service shows "!" instead of a number -- the last known count would read
// as current exactly when nobody can know. Nothing shows while healthy or
// before the first snapshot lands.
const alertBadge = computed<{ text: string; tone: 'critical' | 'warning' | 'unknown' } | null>(() => {
  const summary = liveStats.alertsSummary
  if (!summary) return null
  if (!summary.evaluation_reachable) return { text: '!', tone: 'unknown' }
  if (summary.total === 0) return null
  return {
    text: String(summary.total),
    tone: summary.critical > 0 ? 'critical' : 'warning',
  }
})

const alertBadgeClass = computed(() => {
  if (!alertBadge.value) return ''
  // White, not red: a count of active alerts is a pointer to the Alerts page,
  // not an alarm of its own. The tooltip says how many are critical.
  if (alertBadge.value.tone !== 'unknown') return 'bg-white text-neutral-900 ring-1 ring-border'
  return 'bg-muted text-muted-foreground'
})

const alertBadgeTitle = computed(() => {
  const summary = liveStats.alertsSummary
  if (!summary) return ''
  if (!summary.evaluation_reachable) {
    return `The alert service is unreachable; the count shown is the last known one (from ${new Date(summary.updated_at).toLocaleString()})`
  }
  if (summary.critical > 0) return `${summary.critical} critical and ${summary.warning} warning alerts are active`
  return `${summary.warning} warning alerts are active`
})

const route = useRoute()

// Authentication pages use the minimal layout.
const isLoginPage = computed(() => route.name === RouteNames.Login || route.name === RouteNames.Setup)


// The navigation menu on the left: for a signed-in account, outside the sign-in pages.
const showSidebar = computed(() => authStore.isAuthenticated && !isLoginPage.value)

// Pages kept alive (cached) across navigation so returning is instant and
// local state survives. :include matches against each page's component name
// (declared via defineOptions({ name }) in the page). Cached pages refresh
// live data through their own onActivated hook (or an active prop passed to
// a child, for pages whose polling lives in a child component).
const cachedPageNames = ['ModelsPage', 'ApisPage', 'InfrastructurePage', 'PlaygroundPage']

const { isDark, initTheme } = useTheme()
onMounted(initTheme)
</script>

<style scoped>
.page-enter-enter-active {
  transition: opacity 0.35s ease-out, transform 0.35s ease-out;
}
.page-enter-enter-from {
  opacity: 0;
  transform: translateY(8px);
}
.page-enter-enter-to {
  opacity: 1;
  transform: translateY(0);
}
</style>
