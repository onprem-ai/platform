<template>
  <!-- The navigation menu on the left: the logo, then the pages in their groups; the
       account is the last item of Administration. It collapses to its icons (Ctrl+B,
       or the rail on its edge); on a narrow screen it opens as a sheet. Every group is
       padded 1rem from the edge (px-4). -->
  <Sidebar collapsible="icon" class="group-data-[side=left]:border-r-0">
    <SidebarHeader class="px-4 pt-4">
      <RouterLink
        :to="{ name: RouteNames.Home }"
        class="flex h-10 items-center gap-2 px-2 no-underline text-sidebar-foreground hover:opacity-80 transition-opacity group-data-[collapsible=icon]:px-0 group-data-[collapsible=icon]:justify-center"
        @click="closeMobileSheet"
      >
        <img
          :src="isDark ? '/img/logos/onprem_logo_text_white.svg' : '/img/logos/onprem_logo_text_black.svg'"
          alt="onprem.ai"
          class="h-5 group-data-[collapsible=icon]:hidden"
        />
        <img
          :src="isDark ? '/img/logos/onprem_logo_white.svg' : '/img/logos/onprem_logo_black.svg'"
          alt="onprem.ai"
          class="hidden h-6 w-6 group-data-[collapsible=icon]:block"
        />
        <ControlPlaneVersion class="whitespace-nowrap text-xs text-muted-foreground font-mono group-data-[collapsible=icon]:hidden" />
      </RouterLink>
    </SidebarHeader>

    <SidebarContent>
      <SidebarGroup v-for="group in groups" :key="group.label" class="px-4">
        <SidebarGroupLabel>{{ group.label }}</SidebarGroupLabel>
        <SidebarGroupContent>
          <SidebarMenu>
            <template v-for="item in group.items" :key="item.routeName">
              <!-- Development checkout only: items with a feature flag follow it. -->
              <SidebarMenuItem v-if="!item.featureFlag || featureEnabled(item.featureFlag)">
                <SidebarMenuButton
                  as-child
                  :is-active="isActive(item.routeName)"
                  :tooltip="item.title"
                >
                  <RouterLink :to="{ name: item.routeName }" @click="closeMobileSheet">
                    <component :is="item.icon" />
                    <!-- The alert count sits right after the title, inside the label. -->
                    <span>
                      {{ item.title }}<span
                        v-if="item.routeName === RouteNames.Alerts && alertBadge"
                        :class="[alertBadgeClass, { 'opacity-50': alertBadge.tone === 'warning' }]"
                        :title="alertBadgeTitle"
                        class="ml-3 inline-block rounded-full px-1.5 py-0.5 align-[1px] text-[10px] font-semibold leading-none min-w-[1.25rem] text-center"
                      >{{ alertBadge.text }}</span>
                    </span>
                  </RouterLink>
                </SidebarMenuButton>
              </SidebarMenuItem>
            </template>
            <!-- The account: the last item of Administration, opening its menu (the
                 user name, Account, Change my password, Logout) rather than a page. -->
            <SidebarMenuItem v-if="group.label === 'Administration'">
              <DropdownMenu>
                <DropdownMenuTrigger as-child>
                  <SidebarMenuButton tooltip="User" data-testid="sidebar-user">
                    <User />
                    <span>User</span>
                  </SidebarMenuButton>
                </DropdownMenuTrigger>
                <DropdownMenuContent side="right" align="end" class="min-w-56">
                  <div class="px-2 py-1.5 text-sm">
                    <span class="text-muted-foreground">user:</span> {{ authStore.user?.username }}
                  </div>
                  <DropdownMenuSeparator />
                  <!-- Shown only to a single sign-on account, when the control plane names
                       where it is managed at the identity provider: a conditional item the
                       human directing the UI asked for (2026-10-04). -->
                  <DropdownMenuItem
                    v-if="authStore.accountManagementUrl"
                    as-child
                    data-testid="user-menu-account"
                  >
                    <a :href="authStore.accountManagementUrl" target="_blank" rel="noopener noreferrer">
                      <UserCog class="h-4 w-4 mr-2" />
                      Account
                    </a>
                  </DropdownMenuItem>
                  <!-- Always drawn; disabled with the control plane's reason for an
                       account whose password is not kept here (single sign-on). -->
                  <DropdownMenuItem
                    data-testid="user-menu-change-password"
                    :disabled="changePasswordUnavailableReason !== null"
                    @click="changePasswordOpen = true"
                  >
                    <LockKeyhole class="h-4 w-4 mr-2" />
                    <span class="whitespace-nowrap">Change my password</span>
                    <Tooltip v-if="changePasswordUnavailableReason !== null">
                      <TooltipTrigger as-child>
                        <span
                          class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                          data-testid="user-menu-change-password-reason"
                          :aria-label="changePasswordUnavailableReason"
                        >
                          <Info class="h-3.5 w-3.5" />
                        </span>
                      </TooltipTrigger>
                      <TooltipContent class="max-w-xs">{{ changePasswordUnavailableReason }}</TooltipContent>
                    </Tooltip>
                  </DropdownMenuItem>
                  <DropdownMenuItem @click="authStore.logout()">
                    <LogOut class="h-4 w-4 mr-2" />
                    Logout
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </SidebarMenuItem>
          </SidebarMenu>
        </SidebarGroupContent>
      </SidebarGroup>
    </SidebarContent>

    <SidebarRail />
  </Sidebar>

  <PasswordDialog
    v-model:open="changePasswordOpen"
    title="Change my password"
    :description="changePasswordDescription"
    submit-label="Change password"
    failure-lead="The password was not changed"
    :ask-current-password="hasPassword"
    :submit-password="changeMyPassword"
  />
</template>

<script setup lang="ts">
import type { Component } from 'vue'
import { computed, ref } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import {
  Activity, BarChart3, Bell, BookOpen, Bot, Box, Bug, FlaskConical, Gauge, Info,
  KeyRound, LockKeyhole, LogOut, Map as MapIcon, Network, RefreshCw, Rocket, ScrollText, Server, Settings, User, UserCog,
} from 'lucide-vue-next'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import ControlPlaneVersion from '@/components/ControlPlaneVersion.vue'
import PasswordDialog from '@/components/PasswordDialog.vue'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import {
  Sidebar,
  SidebarContent,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarRail,
  useSidebar,
} from '@/components/ui/sidebar'
import { RouteNames } from '@/router/route-names'
import { useControlPlaneFacts, type FeatureFlagName } from '@/composables/useControlPlaneFacts'
import { useTheme } from '@/composables/useTheme'
import { useAuthStore } from '@/stores'
import { changeOwnPassword } from '@/utils/userCommands'
import { toast } from 'vue-sonner'

type RouteName = (typeof RouteNames)[keyof typeof RouteNames]

interface NavigationItem {
  title: string
  routeName: RouteName
  icon: Component
  /** A control plane feature flag the item follows (development checkout only). */
  featureFlag?: FeatureFlagName
}

defineProps<{
  alertBadge: { text: string; tone: 'critical' | 'warning' | 'unknown' } | null
  alertBadgeClass: string
  alertBadgeTitle: string
}>()

const groups: { label: string; items: NavigationItem[] }[] = [
  {
    label: 'Platform',
    items: [
      { title: 'Models', routeName: RouteNames.Models, icon: Box },
      { title: 'Servers', routeName: RouteNames.Servers, icon: Server },
      { title: 'APIs', routeName: RouteNames.Apis, icon: Network },
      { title: 'Deployments', routeName: RouteNames.Deployments, icon: Rocket },
      { title: 'Playground', routeName: RouteNames.Playground, icon: FlaskConical },
    ],
  },
  {
    label: 'Operations',
    items: [
      { title: 'Status', routeName: RouteNames.Status, icon: Activity },
      { title: 'Locations', routeName: RouteNames.Locations, icon: MapIcon, featureFlag: 'locations' },
      { title: 'Token experience', routeName: RouteNames.TokenExperience, icon: Gauge },
      { title: 'Usage', routeName: RouteNames.Usage, icon: BarChart3 },
      { title: 'Alerts', routeName: RouteNames.Alerts, icon: Bell },
      { title: 'Audit log', routeName: RouteNames.AuditLog, icon: ScrollText },
      { title: 'Error reports', routeName: RouteNames.ErrorReports, icon: Bug },
      { title: 'Documentation', routeName: RouteNames.Docs, icon: BookOpen },
    ],
  },
  {
    label: 'Administration',
    items: [
      { title: 'API / MCP', routeName: RouteNames.McpAccess, icon: KeyRound },
      { title: 'DevOps Agent', routeName: RouteNames.DevopsAgent, icon: Bot, featureFlag: 'devops_agent' },
      { title: 'Updates', routeName: RouteNames.Updates, icon: RefreshCw },
      { title: 'Configuration', routeName: RouteNames.Config, icon: Settings },
    ],
  },
]

const { featureEnabled } = useControlPlaneFacts()
const route = useRoute()
const router = useRouter()
const { isMobile, setOpenMobile } = useSidebar()
const { isDark } = useTheme()
const authStore = useAuthStore()

/** An item is active on its own page and on the pages below its path
 *  (Error reports stays active on one error report's page). */
function isActive(routeName: RouteName): boolean {
  if (route.name === routeName) return true
  const itemPath = router.resolve({ name: routeName }).path
  return route.path.startsWith(`${itemPath}/`)
}

function closeMobileSheet(): void {
  if (isMobile.value) setOpenMobile(false)
}

const changePasswordOpen = ref(false)
/** The control plane's reason the signed-in account may not change its password here. */
const changePasswordUnavailableReason = computed(
  () => authStore.user?.change_own_password_unavailable_reason ?? null,
)
/** Whether the account has a password to confirm the change with: an account the
 * recovery commands made sets its first one without it. */
const hasPassword = computed(() => authStore.user?.has_password === true)
const changePasswordDescription = computed(() =>
  hasPassword.value
    ? 'Enter your current password and the new one. Your other browser sessions are signed out; this one stays signed in.'
    : 'Your account has no password yet. Choose one to sign in with from now on. Your other browser sessions are signed out; this one stays signed in.',
)

async function changeMyPassword(currentPassword: string | null, newPassword: string): Promise<void> {
  await changeOwnPassword(currentPassword, newPassword)
  toast.success('Your password is changed. Your other browser sessions are signed out.')
  // The account now has a password: read it again, so the next change asks for it.
  await authStore.fetchUser()
}
</script>
