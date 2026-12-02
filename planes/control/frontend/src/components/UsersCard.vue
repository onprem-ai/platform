<!-- src/components/UsersCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Users class="h-5 w-5" />
        Users
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        Everyone who can sign in to the control plane, and its service accounts. Roles
        decide what an account may do. Set password gives a local account a new password
        and signs it out. Deactivating an account signs it out and stops its control
        plane API keys; Reactivate undoes it.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div v-if="loading" class="flex items-center text-muted-foreground" data-testid="users-loading">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <template v-else>
        <!-- The control plane's refusal, complete and selectable. -->
        <ApiFailureMessage
          v-if="loadError !== null"
          :failure="loadError"
          data-testid="users-load-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
        <ApiFailureMessage
          v-if="rolesLoadError !== null"
          :failure="rolesLoadError"
          data-testid="roles-load-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Username</TableHead>
              <TableHead>Sign-in</TableHead>
              <TableHead>Roles</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Last sign-in</TableHead>
              <TableHead class="text-right">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow v-if="users.length === 0">
              <TableCell colspan="6" class="text-center text-xs text-muted-foreground">
                N/A
              </TableCell>
            </TableRow>
            <TableRow
              v-for="user in users"
              :key="user.user_id"
              :data-testid="`user-row-${user.username}`"
            >
              <TableCell class="text-xs">
                <div class="font-medium">{{ user.username }}</div>
                <div
                  class="text-muted-foreground"
                  :title="user.email === null ? 'No email address is known for this account' : undefined"
                >{{ user.email ?? 'N/A' }}</div>
              </TableCell>
              <TableCell class="whitespace-nowrap text-xs" :data-testid="`user-kind-${user.username}`">
                {{ SIGN_IN_KIND_LABELS[user.sign_in_kind] }}
              </TableCell>
              <TableCell class="text-xs" :data-testid="`user-roles-${user.username}`">
                <!-- The display names come from list-roles: a spinner until it answered. -->
                <Loader2
                  v-if="roles === null && rolesLoadError === null"
                  class="h-3.5 w-3.5 animate-spin text-muted-foreground"
                  aria-label="Loading"
                />
                <template v-else>{{ roleNames(user) }}</template>
              </TableCell>
              <TableCell class="text-xs" :data-testid="`user-status-${user.username}`">
                <span :class="user.is_active ? '' : 'text-destructive'">
                  {{ user.is_active ? 'active' : 'deactivated' }}
                </span>
              </TableCell>
              <TableCell
                class="whitespace-nowrap text-xs"
                :data-testid="`user-last-sign-in-${user.username}`"
                :title="user.last_sign_in_at === null ? 'This account has not signed in yet' : undefined"
              >{{ user.last_sign_in_at === null ? 'N/A' : formatTimestamp(user.last_sign_in_at) }}</TableCell>
              <TableCell class="text-right">
                <DropdownMenu>
                  <DropdownMenuTrigger as-child>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      class="size-6"
                      :title="`Actions for ${user.username}`"
                      :aria-label="`Actions for ${user.username}`"
                      :data-testid="`user-actions-${user.username}`"
                    >
                      <MoreHorizontal class="h-4 w-4" />
                    </Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end" class="min-w-[180px]">
                    <!-- Every action is always drawn (DEVELOPMENT.md, UI: actions are
                         never hidden); an unavailable one is disabled with the control
                         plane's reason. -->
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`user-roles-action-${user.username}`"
                      :disabled="user.roles_unavailable_reason !== null"
                      @click="openRolesDialog(user)"
                    >
                      <ShieldCheck class="h-3.5 w-3.5" />
                      Roles…
                      <Tooltip v-if="user.roles_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="user.roles_unavailable_reason"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ user.roles_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`set-password-${user.username}`"
                      :disabled="user.set_password_unavailable_reason !== null"
                      @click="openSetPasswordDialog(user)"
                    >
                      <LockKeyhole class="h-3.5 w-3.5" />
                      Set password…
                      <Tooltip v-if="user.set_password_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="user.set_password_unavailable_reason"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ user.set_password_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      class="cursor-pointer text-xs text-destructive focus:text-destructive"
                      :data-testid="`deactivate-user-${user.username}`"
                      :disabled="user.deactivate_unavailable_reason !== null"
                      @click="deactivateAfterConfirmation(user)"
                    >
                      <UserX class="h-3.5 w-3.5" />
                      Deactivate
                      <Tooltip v-if="user.deactivate_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="user.deactivate_unavailable_reason"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ user.deactivate_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`reactivate-user-${user.username}`"
                      :disabled="user.reactivate_unavailable_reason !== null"
                      @click="reactivate(user)"
                    >
                      <UserCheck class="h-3.5 w-3.5" />
                      Reactivate
                      <Tooltip v-if="user.reactivate_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="user.reactivate_unavailable_reason"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ user.reactivate_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
      </template>
    </CardContent>
  </Card>

  <!-- One account's roles: every role, with what it allows and Add or Remove. -->
  <Dialog v-model:open="rolesDialogOpen">
    <DialogContent class="max-w-lg">
      <DialogHeader>
        <DialogTitle>Roles of {{ rolesDialogUser?.username }}</DialogTitle>
        <DialogDescription>
          An account holds one or more roles; together they decide what it may do.
        </DialogDescription>
      </DialogHeader>
      <ul v-if="roles !== null" class="divide-y rounded border">
        <li
          v-for="role in roles"
          :key="role.role"
          class="flex items-center gap-3 p-2"
          :data-testid="`role-row-${role.role}`"
        >
          <div class="min-w-0 flex-1 text-xs">
            <div class="font-medium">{{ role.display_name }}</div>
            <div class="text-muted-foreground">{{ role.description }}</div>
          </div>
          <Button
            v-if="rolesDialogUser !== null && rolesDialogUser.roles.includes(role.role)"
            variant="outline"
            size="sm"
            class="h-7 text-xs"
            :data-testid="`remove-role-${role.role}`"
            :disabled="roleCommandBusy !== null"
            @click="changeRole('remove', role)"
          >
            <Loader2 v-if="roleCommandBusy === role.role" class="h-3.5 w-3.5 animate-spin" />
            Remove
          </Button>
          <Button
            v-else
            variant="outline"
            size="sm"
            class="h-7 text-xs"
            :data-testid="`add-role-${role.role}`"
            :disabled="roleCommandBusy !== null"
            @click="changeRole('add', role)"
          >
            <Loader2 v-if="roleCommandBusy === role.role" class="h-3.5 w-3.5 animate-spin" />
            Add
          </Button>
        </li>
      </ul>
      <ApiFailureMessage
        v-else-if="rolesLoadError !== null"
        :failure="rolesLoadError"
        data-testid="roles-dialog-load-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <div v-else class="flex items-center text-muted-foreground" data-testid="roles-dialog-loading">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <!-- The control plane's refusal, complete, with its error report when it wrote one. -->
      <ApiFailureMessage
        v-if="roleCommandError !== null"
        :failure="roleCommandError"
        data-testid="role-command-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
    </DialogContent>
  </Dialog>

  <PasswordDialog
    v-model:open="setPasswordDialogOpen"
    :title="`Set the password of ${setPasswordUser?.username ?? ''}`"
    :description="setPasswordDescription"
    submit-label="Set password"
    :failure-lead="`The password of ${setPasswordUser?.username ?? ''} was not set`"
    :ask-current-password="false"
    :submit-password="setPassword"
  />
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Users" card: every account, people (password and single
 * sign-on) and service accounts, with its roles, and Roles…, Set password…, Deactivate
 * and Reactivate for each.
 *
 * Which action is available for an account, and why not, is the control plane's
 * answer; the card only renders it. The list is read again after every command,
 * succeeded or refused, because changing one account can change what is available
 * for another (the only active administrator). A role change updates its row from the
 * control plane's answer at once, then reads the list again for the same reason.
 *
 * The roles (display names and descriptions) are their own read, with their own
 * spinner, so the account list never waits for them.
 */
import { computed, onMounted, ref } from 'vue'
import { toast } from 'vue-sonner'
import {
  Info, Loader2, LockKeyhole, MoreHorizontal, ShieldCheck, UserCheck, UserX, Users,
} from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import PasswordDialog from '@/components/PasswordDialog.vue'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'
import {
  addUserRole,
  deactivateUser,
  listRoles,
  listUsers,
  reactivateUser,
  removeUserRole,
  setUserPassword,
  type RoleView,
  type SignInKind,
  type UserView,
} from '@/utils/userCommands'

const SIGN_IN_KIND_LABELS: Record<SignInKind, string> = {
  local: 'Password',
  oidc: 'Single sign-on',
  'service-account': 'Service account',
}

const loading = ref(true)
const loadError = ref<ApiFailure | null>(null)
const users = ref<UserView[]>([])

/** Null until list-roles answered. */
const roles = ref<RoleView[] | null>(null)
const rolesLoadError = ref<ApiFailure | null>(null)

const rolesDialogOpen = ref(false)
const rolesDialogUserId = ref<string | null>(null)
const rolesDialogUser = computed<UserView | null>(
  () => users.value.find((user) => user.user_id === rolesDialogUserId.value) ?? null,
)
/** The role whose command is in flight. */
const roleCommandBusy = ref<string | null>(null)
const roleCommandError = ref<ApiFailure | null>(null)

function formatTimestamp(timestamp: string): string {
  return new Date(timestamp).toLocaleString()
}

async function load(): Promise<void> {
  try {
    users.value = await listUsers()
    loadError.value = null
  } catch (error: unknown) {
    loadError.value = apiFailureOf(error, 'The control plane did not return the list of users')
  } finally {
    loading.value = false
  }
}

async function loadRoles(): Promise<void> {
  try {
    roles.value = await listRoles()
    rolesLoadError.value = null
  } catch (error: unknown) {
    rolesLoadError.value = apiFailureOf(error, 'The control plane did not return the list of roles')
  }
}

onMounted(() => {
  // Two independent reads, each filling its own region (one spinner per request).
  void load()
  void loadRoles()
})

/** The account's roles by display name, in the control plane's order. A role the
 * roles list does not name (the list failed to load) shows its own name. */
function roleNames(user: UserView): string {
  if (user.roles.length === 0) return 'N/A'
  const displayNames = new Map((roles.value ?? []).map((role) => [role.role, role.display_name]))
  return user.roles.map((role) => displayNames.get(role) ?? role).join(', ')
}

function openRolesDialog(user: UserView): void {
  rolesDialogUserId.value = user.user_id
  roleCommandError.value = null
  rolesDialogOpen.value = true
}

function replaceUser(updated: UserView): void {
  users.value = users.value.map((user) => (user.user_id === updated.user_id ? updated : user))
}

async function changeRole(change: 'add' | 'remove', role: RoleView): Promise<void> {
  const user = rolesDialogUser.value
  if (user === null) return
  roleCommandBusy.value = role.role
  roleCommandError.value = null
  try {
    const updated =
      change === 'add'
        ? await addUserRole(user.user_id, role.role)
        : await removeUserRole(user.user_id, role.role)
    replaceUser(updated)
  } catch (error: unknown) {
    const what = change === 'add' ? 'added to' : 'removed from'
    roleCommandError.value = apiFailureOf(error, `${role.display_name} was not ${what} ${user.username}`)
  } finally {
    roleCommandBusy.value = null
  }
  await load()
}

function deactivationConsequence(user: UserView): string {
  const keyCount = user.active_control_plane_api_key_count
  const keys =
    keyCount === 0
      ? 'It has no control plane API keys.'
      : `Its ${keyCount} control plane API ${keyCount === 1 ? 'key stops' : 'keys stop'} working too.`
  return `Deactivate ${user.username}? The account is signed out and cannot sign in again. ${keys} Reactivate undoes this.`
}

async function deactivateAfterConfirmation(user: UserView): Promise<void> {
  if (!window.confirm(deactivationConsequence(user))) return
  try {
    await deactivateUser(user.user_id)
    toast.success(`${user.username} is deactivated.`)
  } catch (error: unknown) {
    showFailureToast(`${user.username} was not deactivated`, error)
  }
  await load()
}

async function reactivate(user: UserView): Promise<void> {
  try {
    await reactivateUser(user.user_id)
    toast.success(`${user.username} is active again.`)
  } catch (error: unknown) {
    showFailureToast(`${user.username} was not reactivated`, error)
  }
  await load()
}

const setPasswordDialogOpen = ref(false)
const setPasswordUser = ref<UserView | null>(null)
const setPasswordDescription = computed(() => {
  const user = setPasswordUser.value
  if (user === null) return ''
  const before = user.has_password
    ? 'The current password stops working.'
    : 'The account has no password yet.'
  return `${before} ${user.username} signs in with the new one, and is signed out of every browser now. Its control plane API keys keep working.`
})

function openSetPasswordDialog(user: UserView): void {
  setPasswordUser.value = user
  setPasswordDialogOpen.value = true
}

async function setPassword(_currentPassword: string | null, newPassword: string): Promise<void> {
  const user = setPasswordUser.value
  if (user === null) return
  replaceUser(await setUserPassword(user.user_id, newPassword))
  toast.success(`The password of ${user.username} is set.`)
}
</script>
