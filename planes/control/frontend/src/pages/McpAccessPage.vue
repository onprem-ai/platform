<template>
  <div class="flex flex-col gap-4">
    <header class="flex items-center justify-between gap-2">
      <div class="flex items-center gap-2">
        <KeyRound class="h-[22px] w-[22px] text-muted-foreground" />
        <h1 class="flex items-center gap-2 text-2xl font-semibold">
          MCP access
          <Button
            variant="ghost"
            size="icon"
            class="h-6 w-6"
            data-testid="mcp-access-info"
            title="How your automation and agents sign in"
            @click="infoOpen = true"
          >
            <Info class="h-4 w-4" />
          </Button>
        </h1>
      </div>
      <!-- The page menu: the operations reference in the documentation, every operation
           agents can run, what it does, and what an agent reads about it. -->
      <DropdownMenu>
        <DropdownMenuTrigger as-child>
          <button
            type="button"
            class="control inline-flex h-8 items-center justify-center px-2"
            title="More options"
            aria-label="More options"
            data-testid="mcp-access-page-menu"
          >
            <Menu class="h-4 w-4" />
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end" class="min-w-[200px]">
          <DropdownMenuItem as-child class="cursor-pointer text-xs">
            <RouterLink
              :to="documentationPageLocation(CONTROL_PLANE_OPERATIONS_DOCS_PAGE)"
              data-testid="control-plane-operations-link"
              title="Every operation agents can run, what it does, and what an agent reads about it"
            >
              <BookOpen class="h-3.5 w-3.5" />
              Read API / MCP Reference
            </RouterLink>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </header>

    <!-- The endpoints: the card look (style.css `.surface`). -->
    <div class="surface grid grid-cols-[auto_1fr] items-center gap-x-3 gap-y-3 p-4 text-sm">
      <span class="text-muted-foreground">MCP endpoint:</span>
      <span class="flex items-center gap-2">
        <code data-testid="mcp-endpoint-url" class="value-pill select-text">{{ mcpEndpointUrl ?? 'N/A' }}</code>
        <CopyButton
          data-testid="copy-mcp-endpoint-url"
          :value="mcpEndpointUrl ?? ''"
          label="the MCP endpoint URL"
          :disabled="mcpEndpointUrl === null"
          disabled-reason="The control plane could not tell the address this page reached it on"
        />
        <span class="text-xs text-muted-foreground">tools grouped by area</span>
      </span>
      <span class="text-muted-foreground">Flat view:</span>
      <span class="flex items-center gap-2">
        <code data-testid="mcp-flat-endpoint-url" class="value-pill select-text">{{ mcpFlatEndpointUrl ?? 'N/A' }}</code>
        <CopyButton
          data-testid="copy-mcp-flat-endpoint-url"
          :value="mcpFlatEndpointUrl ?? ''"
          label="the flat MCP endpoint URL"
          :disabled="mcpFlatEndpointUrl === null"
          disabled-reason="The control plane could not tell the address this page reached it on"
        />
        <span class="text-xs text-muted-foreground">one tool per operation, for clients that search their tools</span>
      </span>
    </div>

    <!-- Agent access by confirmation: the person copies instructions, their agent
         answers with a link, and the confirm page allows the access. No key is copied.
         Always drawn; the line below the button says what was copied last. -->
    <section class="surface flex flex-col gap-2 p-4 text-sm" data-testid="agent-access-instructions">
      <div class="flex flex-wrap items-center gap-2">
        <Button
          variant="outline"
          size="sm"
          class="h-8 gap-1.5 text-xs"
          data-testid="copy-agent-access-instructions"
          :disabled="agentAccessInstructionsPending"
          @click="copyAgentAccessInstructions"
        >
          <Loader2 v-if="agentAccessInstructionsPending" class="animate-spin" aria-label="Loading" />
          <Copy v-else class="h-4 w-4" />
          Copy instructions for my AI agent
        </Button>
        <InfoHint
          :text="AGENT_ACCESS_INFO"
          label="About the instructions for your AI agent"
          data-testid="agent-access-instructions-info"
        />
      </div>
      <ApiFailureMessage
        v-if="agentAccessInstructionsError !== null"
        :failure="agentAccessInstructionsError"
        role="alert"
        data-testid="agent-access-instructions-error"
        class="text-xs text-destructive"
      />
      <p
        v-else
        class="text-xs"
        role="status"
        aria-live="polite"
        data-testid="agent-access-instructions-status"
      >
        <template v-if="agentAccessTicketExpiresAt === null">
          <span class="text-muted-foreground">No instructions copied yet.</span>
        </template>
        <template v-else>
          Paste them to your AI agent; it answers with a link. The ticket in them is
          valid until
          <span data-testid="agent-access-ticket-expires-at">{{ formatTimestamp(agentAccessTicketExpiresAt) }}</span>.
        </template>
      </p>
    </section>

    <ApiFailureMessage
      v-if="loadError !== null"
      :failure="loadError"
      data-testid="mcp-access-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />

    <section class="flex flex-col gap-2">
      <div class="flex items-center gap-2">
        <h2 class="text-sm font-semibold">Control plane API keys</h2>
        <!-- What the keys are for, one click away. -->
        <InfoHint :text="CONTROL_PLANE_API_KEYS_INFO" data-testid="control-plane-api-keys-intro" />
        <Button
          variant="outline"
          size="sm"
          class="ml-auto h-8 gap-1.5 text-xs"
          data-testid="create-control-plane-api-key"
          @click="openCreateControlPlaneApiKeyDialog"
        >
          <Plus class="h-4 w-4" />
          Add key
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              class="control inline-flex items-center justify-center px-2 h-8"
              title="More options"
              data-testid="control-plane-api-keys-menu"
            >
              <Menu class="h-4 w-4" />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[160px]">
            <DropdownMenuSub v-model:open="showSubmenuOpen">
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                Show
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[160px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="control-plane-api-keys-show-revoked"
                    @click="toggleShowRevokedControlPlaneApiKeys"
                  >
                    <Check v-if="showRevokedControlPlaneApiKeys" class="mr-2 h-3.5 w-3.5" />
                    <span v-else class="mr-2 h-3.5 w-3.5 inline-block" />
                    Revoked Keys
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
      <!-- A table on the page by itself: the card look (style.css `.surface`). -->
      <div class="surface overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>User</TableHead>
              <TableHead>Key</TableHead>
              <TableHead>Created</TableHead>
              <TableHead>Last used</TableHead>
              <TableHead>Expires</TableHead>
              <TableHead>Allowed IPs</TableHead>
              <TableHead>Scopes</TableHead>
              <TableHead>State</TableHead>
              <TableHead class="text-right">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <!-- Not answered yet: a spinner, never text and never the empty list
                 (DEVELOPMENT.md, UI: loading is a state of its own). A failed read is
                 the message above the table. -->
            <TableRow v-if="controlPlaneApiKeys === null && loadError === null" data-testid="control-plane-api-keys-loading">
              <TableCell colspan="10"><Loader2 class="h-4 w-4 animate-spin text-muted-foreground" aria-label="Loading" /></TableCell>
            </TableRow>
            <TableRow v-else-if="controlPlaneApiKeys === null" data-testid="control-plane-api-keys-not-answered">
              <TableCell colspan="10" class="text-sm text-muted-foreground">N/A</TableCell>
            </TableRow>
            <TableRow v-else-if="controlPlaneApiKeys.length === 0" data-testid="control-plane-api-keys-empty">
              <TableCell colspan="10" class="text-sm text-muted-foreground">
                {{
                  showRevokedControlPlaneApiKeys
                    ? 'No control plane API key exists yet.'
                    : 'No active control plane API key. Revoked ones, if any, appear with Show → Revoked Keys in the menu.'
                }}
              </TableCell>
            </TableRow>
            <TableRow
              v-for="controlPlaneApiKey in controlPlaneApiKeys ?? []"
              :key="controlPlaneApiKey.control_plane_api_key_id"
              :data-testid="`control-plane-api-key-${controlPlaneApiKey.username}-${controlPlaneApiKey.name}`"
            >
              <TableCell class="font-mono text-sm">{{ controlPlaneApiKey.name }}</TableCell>
              <TableCell class="text-sm">{{ controlPlaneApiKey.username }}</TableCell>
              <TableCell
                class="font-mono text-xs"
                :data-testid="`control-plane-api-key-prefix-${controlPlaneApiKey.name}`"
                :title="
                  controlPlaneApiKey.key_prefix === null
                    ? 'This key was provided to the deployment as its digest: no character of it is known here.'
                    : controlPlaneApiKey.secret_stored
                      ? 'A prefix for display. An encrypted copy of the key is stored for a control plane agent.'
                      : 'Only a prefix is kept; the key is shown once, when it is created.'
                "
              >
                {{ controlPlaneApiKey.key_prefix === null ? 'N/A' : `${controlPlaneApiKey.key_prefix}…` }}
                <span
                  v-if="controlPlaneApiKey.secret_stored"
                  :data-testid="`control-plane-api-key-stored-${controlPlaneApiKey.name}`"
                  class="ml-2 inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 font-sans text-[10px] font-medium text-muted-foreground"
                >
                  <Lock class="h-3 w-3" />
                  stored
                </span>
              </TableCell>
              <TableCell class="whitespace-nowrap text-xs">{{ formatTimestamp(controlPlaneApiKey.created_at) }}</TableCell>
              <TableCell
                class="whitespace-nowrap text-xs"
                :data-testid="`control-plane-api-key-last-used-${controlPlaneApiKey.name}`"
                :title="controlPlaneApiKey.last_used_at === null ? 'This control plane API key has not signed in yet' : undefined"
              >{{ controlPlaneApiKey.last_used_at === null ? 'N/A' : formatTimestamp(controlPlaneApiKey.last_used_at) }}</TableCell>
              <TableCell
                class="whitespace-nowrap text-xs"
                :data-testid="`control-plane-api-key-expires-${controlPlaneApiKey.name}`"
              >{{ controlPlaneApiKey.expires_at === null ? 'never' : formatTimestamp(controlPlaneApiKey.expires_at) }}</TableCell>
              <TableCell
                class="font-mono text-xs"
                :data-testid="`control-plane-api-key-works-from-${controlPlaneApiKey.name}`"
                :title="controlPlaneApiKey.allowed_source_ranges === null ? 'This key has no address limit: it works from any network address' : 'A request with this key from any other address is refused'"
              >{{ controlPlaneApiKey.allowed_source_ranges === null ? 'any address' : controlPlaneApiKey.allowed_source_ranges.join(', ') }}</TableCell>
              <TableCell
                class="text-xs"
                :data-testid="`control-plane-api-key-scopes-${controlPlaneApiKey.name}`"
                :title="controlPlaneApiKey.scopes.includes(KEY_SCOPE_ALL_OF_ACCOUNT) ? 'Everything its account\'s roles allow at each request' : 'Only these permissions, and only while the account\'s roles allow them'"
              >{{ controlPlaneApiKey.scopes.join(', ') }}</TableCell>
              <TableCell class="text-xs" :data-testid="`control-plane-api-key-state-${controlPlaneApiKey.name}`">
                <span
                  v-if="controlPlaneApiKey.revoked_at !== null"
                  class="text-destructive"
                >revoked {{ formatTimestamp(controlPlaneApiKey.revoked_at) }}</span>
                <span v-else-if="controlPlaneApiKey.expired" class="text-destructive">expired</span>
                <span v-else>active</span>
              </TableCell>
              <TableCell class="text-right">
                <DropdownMenu>
                  <DropdownMenuTrigger as-child>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      class="size-6"
                      :title="`Actions for ${controlPlaneApiKey.name}`"
                      :aria-label="`Actions for ${controlPlaneApiKey.name}`"
                      :data-testid="`control-plane-api-key-actions-${controlPlaneApiKey.name}`"
                    >
                      <MoreHorizontal class="h-4 w-4" />
                    </Button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="end" class="min-w-[160px]">
                    <!-- Always drawn (DEVELOPMENT.md, UI: actions are never hidden). Show
                         Key is disabled with the control plane's reason when the
                         signed-in user cannot read this key back. -->
                    <DropdownMenuItem
                      class="cursor-pointer text-xs"
                      :data-testid="`show-control-plane-api-key-${controlPlaneApiKey.name}`"
                      :disabled="controlPlaneApiKey.secret_unavailable_reason !== null"
                      @click="showControlPlaneApiKey(controlPlaneApiKey)"
                    >
                      <Eye class="h-3.5 w-3.5" />
                      Show Key
                      <Tooltip v-if="controlPlaneApiKey.secret_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="controlPlaneApiKey.secret_unavailable_reason"
                            :data-testid="`show-control-plane-api-key-unavailable-${controlPlaneApiKey.name}`"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ controlPlaneApiKey.secret_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                    <DropdownMenuSeparator />
                    <!-- Revoke is disabled with the control plane's reason when the
                         signed-in user cannot revoke this key. -->
                    <DropdownMenuItem
                      class="cursor-pointer text-xs text-destructive focus:text-destructive"
                      :data-testid="`revoke-control-plane-api-key-${controlPlaneApiKey.name}`"
                      :disabled="controlPlaneApiKey.revoke_unavailable_reason !== null"
                      @click="revokeControlPlaneApiKeyAfterConfirmation(controlPlaneApiKey)"
                    >
                      <Ban class="h-3.5 w-3.5" />
                      Revoke
                      <Tooltip v-if="controlPlaneApiKey.revoke_unavailable_reason !== null">
                        <TooltipTrigger as-child>
                          <span
                            class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                            :aria-label="controlPlaneApiKey.revoke_unavailable_reason"
                            :data-testid="`revoke-control-plane-api-key-unavailable-${controlPlaneApiKey.name}`"
                          >
                            <Info class="h-3.5 w-3.5" />
                          </span>
                        </TooltipTrigger>
                        <TooltipContent class="max-w-xs">{{ controlPlaneApiKey.revoke_unavailable_reason }}</TooltipContent>
                      </Tooltip>
                    </DropdownMenuItem>
                  </DropdownMenuContent>
                </DropdownMenu>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
      </div>
    </section>

    <Dialog v-model:open="createControlPlaneApiKeyOpen">
      <DialogContent class="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Create a control plane API key</DialogTitle>
          <DialogDescription>
            The control plane API key acts as you ({{ auth.user?.username ?? 'N/A' }}), with
            your permissions. It is shown once, when it is created; only its digest is kept,
            unless you choose to store an encrypted copy below.
          </DialogDescription>
        </DialogHeader>
        <form class="flex flex-col gap-4" @submit.prevent="submitCreateControlPlaneApiKey">
          <!-- Each field: its label, the info icon with the explanation, the control.
               No help line under a field. -->
          <div class="flex flex-col gap-1 text-sm">
            <span class="flex items-center gap-1">
              <Label for="control-plane-api-key-name-input">Name</Label>
              <InfoHint
                :text="controlPlaneApiKeyNameExplanation"
                label="About Name"
                data-testid="control-plane-api-key-name-rule"
              />
            </span>
            <Input
              id="control-plane-api-key-name-input"
              v-model="controlPlaneApiKeyName"
              data-testid="control-plane-api-key-name-input"
              placeholder="claude-code"
              required
            />
          </div>
          <div class="flex flex-col gap-1 text-sm">
            <span class="flex items-center gap-1">
              <Label for="control-plane-api-key-lifetime">Expires after</Label>
              <InfoHint
                :text="LIFETIME_EXPLANATION"
                label="About Expires after"
                data-testid="control-plane-api-key-lifetime-info"
              />
            </span>
            <select
              id="control-plane-api-key-lifetime"
              v-model="controlPlaneApiKeyLifetimeDays"
              data-testid="control-plane-api-key-lifetime"
              class="h-9 w-full rounded-md border border-input bg-background px-2 text-sm"
            >
              <option
                v-for="lifetimeDays in controlPlaneApiKeyLifetimeChoices"
                :key="lifetimeDays ?? 'never'"
                :value="lifetimeDays"
              >{{ lifetimeDays === null ? 'Never' : `${lifetimeDays} days` }}</option>
            </select>
          </div>
          <AllowedSourceRangesField
            v-model="controlPlaneApiKeyWorksFrom"
            :request-source-address="requestSourceAddress"
            :request-source-address-answered="controlPlaneApiKeys !== null"
          />
          <!-- What the key may do: the scope picker the agent access confirm page
               shares. -->
          <ControlPlaneApiKeyScopePicker
            v-model="controlPlaneApiKeyScopeSelection"
            :choices="controlPlaneApiKeyScopeChoices"
            :choices-failed="controlPlaneApiKeyScopeChoices === null && loadError !== null"
          />
          <!-- The opt-in. This is the only moment the choice exists: the key is
               generated by this request and cannot be recovered afterwards. -->
          <div class="flex items-center gap-3 rounded-md border p-3">
            <Switch
              id="control-plane-api-key-store-secret-value"
              v-model="controlPlaneApiKeyStoreSecretValue"
              data-testid="control-plane-api-key-store-secret-value"
            />
            <Label for="control-plane-api-key-store-secret-value" class="cursor-pointer">
              Store API key value
            </Label>
            <InfoHint
              :text="STORE_SECRET_VALUE_EXPLANATION"
              label="About Store API key value"
              data-testid="control-plane-api-key-store-secret-value-info"
            />
          </div>
          <ApiFailureMessage
            v-if="createControlPlaneApiKeyError !== null"
            :failure="createControlPlaneApiKeyError"
            data-testid="control-plane-api-key-error"
            class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
          />
          <DialogFooter>
            <Button type="button" variant="outline" @click="createControlPlaneApiKeyOpen = false">Cancel</Button>
            <Button type="submit" data-testid="control-plane-api-key-submit" :disabled="createControlPlaneApiKeyPending">
              {{ createControlPlaneApiKeyPending ? 'Creating…' : 'Create' }}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>

    <!-- A key read back from its stored copy; it lives only in this dialog's state and
         is dropped when the dialog closes. -->
    <Dialog
      :open="shownControlPlaneApiKey !== null"
      @update:open="(open: boolean) => { if (!open) shownControlPlaneApiKey = null }"
    >
      <DialogContent v-if="shownControlPlaneApiKey !== null" class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{{ shownControlPlaneApiKey.name }}</DialogTitle>
          <DialogDescription>
            This control plane API key acts as you. Keep it as secret as your password;
            showing it is recorded in the audit log.
          </DialogDescription>
        </DialogHeader>
        <SecretValueField
          :value="shownControlPlaneApiKey.key"
          label="control plane API key"
          test-id="control-plane-api-key-shown-key"
        />
        <DialogFooter>
          <Button @click="shownControlPlaneApiKey = null">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- The key lives only in this dialog's state and is dropped when it closes. -->
    <Dialog
      :open="createdControlPlaneApiKey !== null"
      @update:open="(open: boolean) => { if (!open) createdControlPlaneApiKey = null }"
    >
      <DialogContent v-if="createdControlPlaneApiKey !== null" class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{{ createdControlPlaneApiKey.name }}, acting as {{ createdControlPlaneApiKey.username }}</DialogTitle>
          <DialogDescription>
            Copy the control plane API key now: it is not shown again. Configure your
            agent's MCP client with the endpoint and this key as a bearer token.
          </DialogDescription>
        </DialogHeader>
        <SecretValueField
          :value="createdControlPlaneApiKey.key"
          label="control plane API key"
          test-id="control-plane-api-key-created-key"
        />
        <!-- The example names the key by placeholder on screen; its copy button copies
             it with the key filled in, so it too can be used without the key showing. -->
        <div class="relative">
          <pre
            data-testid="control-plane-api-key-created-example"
            class="select-text overflow-auto whitespace-pre-wrap break-all rounded-md border bg-muted/40 p-3 pr-8 font-mono text-xs"
          >{{ mcpClientExample('<control plane API key>') }}</pre>
          <CopyButton
            class="absolute right-2 top-2"
            data-testid="control-plane-api-key-created-example-copy"
            :value="mcpClientExample(createdControlPlaneApiKey.key)"
            label="the MCP client configuration with the key"
          />
        </div>
        <DialogFooter>
          <Button @click="createdControlPlaneApiKey = null">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <Dialog v-model:open="infoOpen">
      <DialogContent class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>How your automation and agents sign in</DialogTitle>
          <DialogDescription>Control plane API keys and the MCP endpoint.</DialogDescription>
        </DialogHeader>
        <div class="flex flex-col gap-3 text-sm" data-testid="mcp-access-info-text">
          <p>
            A control plane API key is sent as
            <code>Authorization: Bearer &lt;control plane API key&gt;</code> to the control
            plane's API or its MCP endpoint. It acts as the person who created it, with
            exactly that person's permissions, and every action it takes is recorded in the
            audit log under their name.
          </p>
          <p>
            Create one control plane API key for each program or agent and name it after it:
            the list then shows which one was last used, and revoking one stops that client
            alone. Control plane API keys open the control plane only; clients of the
            inference API use API gateway keys.
          </p>
          <p>
            The MCP endpoint offers every command these pages use, plus the live data the
            pages show, grouped by area: each area has one tool for the operations that only
            read and one for those that change state, and describe_operation answers an
            operation's exact arguments. A call with wrong arguments answers them too. The
            flat view offers the same operations one tool each, for agent clients that
            search their tools themselves. Operations that take something away are marked,
            so an agent client can ask before running them.
          </p>
          <p>
            A control plane API key cannot create control plane API keys, show env file
            values, change accounts or the single sign-on settings, or rotate the root
            certificate unless those privileged permissions were ticked when it was
            created, so a leaked key without them cannot spread. Revoke a control plane API
            key here and it stops working on its next request.
          </p>
          <p>
            To connect your own AI agent without creating a key, choose Copy instructions
            for my AI agent and paste them to the agent. It makes one half of a key itself
            and answers with a link; on the page the link opens you allow the access, for
            hours or days and from the addresses you name, and give the agent the short
            code the page shows. The access is listed here like every key.
          </p>
          <p>
            The same operations are HTTP routes: the control plane's OpenAPI document is
            <code class="font-mono">GET /api/v1/openapi.json</code> at this address. The
            Automation via APIs and CLI guide under Documentation explains the API, MCP and the
            command line.
          </p>
        </div>
        <DialogFooter>
          <Button @click="infoOpen = false">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * The MCP access page: the control plane API keys a user's automation and agents
 * operate the platform with, acting as that user.
 *
 * The commands need the privileged permission control-plane-api-keys:write, which a
 * browser session holds with its roles and a key only when it is named on it. An
 * administrator sees and revokes every
 * control plane API key; any other operator sees and revokes their own. A key acts
 * as whoever created it and appears once, in the dialog that follows its creation,
 * and nowhere else.
 */
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  Ban,
  BookOpen,
  Check,
  Copy,
  Eye,
  Info,
  KeyRound,
  Loader2,
  Lock,
  Menu,
  MoreHorizontal,
  Plus,
} from 'lucide-vue-next'

import { Button } from '@/components/ui/button'
import AllowedSourceRangesField from '@/components/AllowedSourceRangesField.vue'
import ControlPlaneApiKeyScopePicker from '@/components/ControlPlaneApiKeyScopePicker.vue'
import CopyButton from '@/components/CopyButton.vue'
import SecretValueField from '@/components/SecretValueField.vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import DropdownMenuSub from '@/components/ui/dropdown-menu/DropdownMenuSub.vue'
import DropdownMenuSubContent from '@/components/ui/dropdown-menu/DropdownMenuSubContent.vue'
import DropdownMenuSubTrigger from '@/components/ui/dropdown-menu/DropdownMenuSubTrigger.vue'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { documentationPageLocation } from '@/composables/useDocumentation'
import { useAuthStore } from '@/stores/auth'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import { copyToClipboard } from '@/utils/clipboard'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import {
  KEY_SCOPE_ALL_OF_ACCOUNT,
  createControlPlaneApiKey,
  getAgentAccessInstructions,
  listControlPlaneApiKeys,
  revealControlPlaneApiKey,
  revokeControlPlaneApiKey,
  type RevealedControlPlaneApiKey,
  type ControlPlaneApiKeyView,
  type CreatedControlPlaneApiKey,
} from '@/utils/controlPlaneApiKeyCommands'
import {
  allOfAccountScopeSelection,
  allowedSourceRangesOfText,
  scopesOfSelection,
  type ControlPlaneApiKeyScopeChoices,
  type ControlPlaneApiKeyScopeSelection,
} from '@/utils/controlPlaneApiKeyForm'

/** What control plane API keys are for, behind the info icon beside their title. */
const CONTROL_PLANE_API_KEYS_INFO =
  'Control plane API keys let your automation and agents operate the platform through its API '
  + 'and MCP endpoint, as you, with your permissions.'

/** What "Copy instructions for my AI agent" is for, behind the info icon beside it. */
const AGENT_ACCESS_INFO =
  'Connect your own AI agent without creating a key: the instructions hold a ticket for '
  + 'your account and no key is copied.\n'
  + 'Paste the instructions to your own AI agent. It makes one half of a key itself and answers '
  + 'with a link. On the page the link opens you allow the access, for hours or days and from '
  + 'the addresses you name, and the page shows a short code to give the agent. No key is '
  + 'ever copied, and the access is listed here like every key. The ticket in the '
  + 'instructions is for your account, works for a few minutes, and alone opens nothing.'

/** What the info icons of the create dialog open. */
const NAME_IT_AFTER = 'Name it after the program or agent that will use it.'
const LIFETIME_EXPLANATION =
  'The key stops working on that day; a key that never expires works until it is revoked.'
const STORE_SECRET_VALUE_EXPLANATION =
  'Keep an encrypted copy so a control plane agent can act with this key, for example to '
  + 'heal the platform on its own. Off by default. Revoking the key clears the copy.'

const auth = useAuthStore()

/** The Documentation page's slug of the operations reference. */
const CONTROL_PLANE_OPERATIONS_DOCS_PAGE = 'reference/control-plane-operations'

const controlPlaneApiKeys = ref<ControlPlaneApiKeyView[] | null>(null)
const mcpEndpointUrl = ref<string | null>(null)
const mcpFlatEndpointUrl = ref<string | null>(null)
const loadError = ref<ApiFailure | null>(null)
const infoOpen = ref(false)

const showSubmenuOpen = ref(false)
/** Revoked control plane API keys stay out of the table until the operator asks. */
const showRevokedControlPlaneApiKeys = ref(false)

const createControlPlaneApiKeyOpen = ref(false)
const controlPlaneApiKeyName = ref('')
const controlPlaneApiKeyStoreSecretValue = ref(false)
/** What the new key may do, as the scope picker holds it. */
const controlPlaneApiKeyScopeSelection = ref<ControlPlaneApiKeyScopeSelection>(
  allOfAccountScopeSelection(),
)
/** What a new key may be given, as the control plane answered for this account; null
 * until it answered. */
const controlPlaneApiKeyScopeChoices = ref<ControlPlaneApiKeyScopeChoices | null>(null)
/** The "Allowed IPs" field's text: addresses or ranges; empty means any address. */
const controlPlaneApiKeyWorksFrom = ref('')
/** The address the control plane saw this browser's request come from; null until it
 * answered, and when it could not tell. */
const requestSourceAddress = ref<string | null>(null)
/** The lifetimes the control plane offers, and the one it preselects. */
const controlPlaneApiKeyLifetimeChoices = ref<(number | null)[]>([])
const controlPlaneApiKeyDefaultLifetimeDays = ref<number | null>(null)
const controlPlaneApiKeyLifetimeDays = ref<number | null>(null)
const createControlPlaneApiKeyPending = ref(false)
const createControlPlaneApiKeyError = ref<ApiFailure | null>(null)

/** A key the create dialog made: the control plane generated it whole, so `key` is
 * set (a two-part key is made on the agent access confirm page only). */
type CreatedWholeControlPlaneApiKey = CreatedControlPlaneApiKey & { key: string }
const createdControlPlaneApiKey = ref<CreatedWholeControlPlaneApiKey | null>(null)

/** Copying the agent access instructions: the request in flight, its refusal, and
 * until when the ticket in the instructions copied last is valid. */
const agentAccessInstructionsPending = ref(false)
const agentAccessInstructionsError = ref<ApiFailure | null>(null)
const agentAccessTicketExpiresAt = ref<string | null>(null)
/** A key read back from its stored copy, shown until its dialog closes. */
const shownControlPlaneApiKey = ref<RevealedControlPlaneApiKey | null>(null)

/** What a new key's name may be, in the control plane's words; null until listed. */
const controlPlaneApiKeyNameRule = ref<string | null>(null)
/** The name rule is the control plane's; before it answered, the text holds only what
 * the page itself knows. */
const controlPlaneApiKeyNameExplanation = computed(() =>
  controlPlaneApiKeyNameRule.value === null
    ? NAME_IT_AFTER
    : `${controlPlaneApiKeyNameRule.value} ${NAME_IT_AFTER}`,
)

/** A page that sends the operator here to make a key for the DevOps agent
 * (`?create=devops-agent`): the create dialog opens at once, with a stored copy on,
 * which the agent needs to act with the key. */
const DEVOPS_AGENT_KEY_REQUEST = 'devops-agent'
const route = useRoute()
const router = useRouter()

onMounted(async () => {
  await refreshControlPlaneApiKeys()
  if (route.query.create === DEVOPS_AGENT_KEY_REQUEST) {
    openCreateControlPlaneApiKeyDialog()
    controlPlaneApiKeyStoreSecretValue.value = true
    const remainingQuery = { ...route.query }
    delete remainingQuery.create
    void router.replace({ path: route.path, query: remainingQuery })
  }
})

async function refreshControlPlaneApiKeys(): Promise<void> {
  try {
    const controlPlaneApiKeyList = await listControlPlaneApiKeys(
      showRevokedControlPlaneApiKeys.value,
    )
    controlPlaneApiKeys.value = controlPlaneApiKeyList.control_plane_api_keys
    mcpEndpointUrl.value = controlPlaneApiKeyList.mcp_endpoint_url
    mcpFlatEndpointUrl.value = controlPlaneApiKeyList.mcp_flat_endpoint_url
    controlPlaneApiKeyNameRule.value = controlPlaneApiKeyList.name_rule
    controlPlaneApiKeyLifetimeChoices.value = controlPlaneApiKeyList.lifetime_day_choices
    controlPlaneApiKeyDefaultLifetimeDays.value = controlPlaneApiKeyList.default_lifetime_days
    controlPlaneApiKeyScopeChoices.value = {
      permission_scope_choices: controlPlaneApiKeyList.permission_scope_choices,
      privileged_scope_choices: controlPlaneApiKeyList.privileged_scope_choices,
      read_only_scope_choices: controlPlaneApiKeyList.read_only_scope_choices,
    }
    requestSourceAddress.value = controlPlaneApiKeyList.request_source_address
    loadError.value = null
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The control plane API keys could not be listed')
  }
}

function toggleShowRevokedControlPlaneApiKeys(): void {
  showRevokedControlPlaneApiKeys.value = !showRevokedControlPlaneApiKeys.value
  void refreshControlPlaneApiKeys()
}

function openCreateControlPlaneApiKeyDialog(): void {
  controlPlaneApiKeyName.value = ''
  controlPlaneApiKeyStoreSecretValue.value = false
  controlPlaneApiKeyScopeSelection.value = allOfAccountScopeSelection()
  controlPlaneApiKeyWorksFrom.value = ''
  controlPlaneApiKeyLifetimeDays.value = controlPlaneApiKeyDefaultLifetimeDays.value
  createControlPlaneApiKeyError.value = null
  createControlPlaneApiKeyOpen.value = true
}

async function submitCreateControlPlaneApiKey(): Promise<void> {
  createControlPlaneApiKeyPending.value = true
  createControlPlaneApiKeyError.value = null
  try {
    const created = await createControlPlaneApiKey({
      name: controlPlaneApiKeyName.value,
      store_secret_value: controlPlaneApiKeyStoreSecretValue.value,
      lifetime_days: controlPlaneApiKeyLifetimeDays.value,
      scopes: scopesOfSelection(controlPlaneApiKeyScopeSelection.value),
      allowed_source_ranges: allowedSourceRangesOfText(controlPlaneApiKeyWorksFrom.value),
    })
    await refreshControlPlaneApiKeys()
    if (created.key === null) {
      // The dialog asks for a whole key; an answer without one cannot be shown.
      createControlPlaneApiKeyError.value = localFailure(
        `The control plane created the key ${created.name} but answered no key value, so `
          + 'it cannot be shown. Revoke it in the list and create a new one.',
      )
      return
    }
    createdControlPlaneApiKey.value = { ...created, key: created.key }
    createControlPlaneApiKeyOpen.value = false
  } catch (error) {
    createControlPlaneApiKeyError.value = apiFailureOf(
      error,
      'The control plane API key could not be created',
    )
  } finally {
    createControlPlaneApiKeyPending.value = false
  }
}

/** Fetch the instructions, with a fresh ticket for this account, and copy them. */
async function copyAgentAccessInstructions(): Promise<void> {
  agentAccessInstructionsPending.value = true
  agentAccessInstructionsError.value = null
  try {
    const instructions = await getAgentAccessInstructions()
    await copyToClipboard(instructions.instructions_markdown, 'Instructions copied')
    agentAccessTicketExpiresAt.value = instructions.agent_access_ticket_expires_at
  } catch (error) {
    agentAccessInstructionsError.value = apiFailureOf(
      error,
      'The instructions for your AI agent could not be made',
    )
  } finally {
    agentAccessInstructionsPending.value = false
  }
}

async function showControlPlaneApiKey(controlPlaneApiKey: ControlPlaneApiKeyView): Promise<void> {
  if (controlPlaneApiKey.secret_unavailable_reason !== null) return
  try {
    shownControlPlaneApiKey.value = await revealControlPlaneApiKey(
      controlPlaneApiKey.control_plane_api_key_id,
    )
    loadError.value = null
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The control plane API key could not be shown')
  }
}

async function revokeControlPlaneApiKeyAfterConfirmation(
  controlPlaneApiKey: ControlPlaneApiKeyView,
): Promise<void> {
  if (controlPlaneApiKey.revoke_unavailable_reason !== null) return
  if (
    !window.confirm(
      `Revoke the control plane API key ${controlPlaneApiKey.name} of ` +
        `${controlPlaneApiKey.username}? The client using it stops working on its next ` +
        'request. This cannot be undone.',
    )
  ) {
    return
  }
  try {
    await revokeControlPlaneApiKey(controlPlaneApiKey.control_plane_api_key_id)
    // The control plane decides which keys the list holds; ask it again.
    await refreshControlPlaneApiKeys()
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The control plane API key could not be revoked')
  }
}

function mcpClientExample(controlPlaneApiKey: string): string {
  return JSON.stringify(
    {
      mcpServers: {
        'onprem-ai': {
          type: 'http',
          url: mcpEndpointUrl.value ?? 'N/A',
          headers: { Authorization: `Bearer ${controlPlaneApiKey}` },
        },
      },
    },
    null,
    2,
  )
}

function formatTimestamp(timestamp: string): string {
  return new Date(timestamp).toLocaleString()
}
</script>
