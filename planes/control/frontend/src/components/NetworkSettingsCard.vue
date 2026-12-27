<!-- src/components/NetworkSettingsCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Settings2 class="h-5 w-5" />
        Network settings
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The addresses and ports of each control plane machine. They are in its config file,
        <code class="select-text break-words">/etc/onprem-ai/control-plane/config.env</code>.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <ApiFailureMessage
        v-if="failure !== null"
        :failure="failure"
        data-testid="network-settings-error"
        class="rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <p
        v-if="restarting"
        role="status"
        data-testid="network-settings-restarting"
        class="flex items-center gap-2 text-xs text-muted-foreground"
      >
        <Loader2 class="h-4 w-4 animate-spin" aria-hidden="true" />
        The control plane restarts with the new settings. This page reconnects on its own.
      </p>
      <div v-if="machines === null && failure === null" data-testid="network-settings-loading" class="flex items-center text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <p v-else-if="machines?.length === 0" class="text-xs text-muted-foreground">
        No control plane machine has registered yet.
      </p>
      <section
        v-for="machine in machines ?? []"
        :key="machine.control_plane_node_id"
        class="space-y-3 rounded-lg border p-3"
        :data-testid="`network-settings-${machine.control_plane_node_id}`"
      >
        <div class="flex items-center justify-between gap-2">
          <h3 class="text-sm font-medium">{{ machine.hostname }}</h3>
          <div class="flex items-center gap-1">
            <InfoHint
              v-if="unavailableReason(machine) !== null"
              data-testid="network-settings-change-why"
              :text="unavailableReason(machine) ?? ''"
            />
            <Button
              variant="outline"
              size="sm"
              data-testid="network-settings-change"
              :aria-label="`Change the network settings of ${machine.hostname}`"
              :disabled="unavailableReason(machine) !== null"
              @click="machineToChange = machine"
            >
              Change
            </Button>
          </div>
        </div>
        <dl class="grid grid-cols-[auto_1fr] items-start gap-x-4 gap-y-2 text-xs">
          <template v-for="field in NETWORK_SETTING_FIELDS" :key="field.name">
            <dt class="text-muted-foreground">{{ field.label }}</dt>
            <dd class="flex flex-wrap items-center gap-1" :data-testid="`network-setting-${field.name}`">
              <span v-if="shownValue(machine, field.name) !== null" class="select-text break-all">{{ shownValue(machine, field.name) }}</span>
              <span v-else class="text-muted-foreground">N/A</span>
              <InfoHint :text="field.help" :label="`About ${field.label}`" />
            </dd>
          </template>
          <dt class="text-muted-foreground">In transition</dt>
          <dd class="flex items-start gap-1" data-testid="network-settings-transition">
            <NetworkTransitionSteps v-if="machine.transition !== null" :transition="machine.transition" />
            <span v-else class="text-muted-foreground">Nothing</span>
            <InfoHint :text="TRANSITION_HINT" label="About In transition" />
          </dd>
          <dt class="text-muted-foreground">Previous inference node port</dt>
          <dd class="flex items-center gap-1" data-testid="network-settings-previous-node-port">
            <span :class="{ 'text-muted-foreground': machine.previous_node_connect_https_port === null }">{{ machine.previous_node_connect_https_port ?? 'N/A' }}</span>
            <InfoHint :text="PREVIOUS_NODE_PORT_HINT" label="About Previous inference node port" />
          </dd>
          <dt class="text-muted-foreground">Previous web UI port</dt>
          <dd class="flex items-center gap-1" data-testid="network-settings-previous-admin-port">
            <span :class="{ 'text-muted-foreground': machine.previous_admin_https_port === null }">{{ machine.previous_admin_https_port ?? 'N/A' }}</span>
            <InfoHint :text="PREVIOUS_ADMIN_PORT_HINT" label="About Previous web UI port" />
          </dd>
          <dt class="text-muted-foreground">Edits not applied</dt>
          <dd class="flex items-center gap-1" data-testid="network-settings-edits-not-applied">
            <span
              class="select-text break-words"
              :class="{ 'text-muted-foreground': machine.edits_not_applied.length === 0 }"
            >{{ machine.edits_not_applied.length === 0 ? 'None' : machine.edits_not_applied.join(', ') }}</span>
            <InfoHint :text="EDITS_HINT" label="About Edits not applied" />
          </dd>
          <dt class="text-muted-foreground">Last change made here</dt>
          <dd>
            <NetworkSettingsLastChange v-if="machine.last_change !== null" :change="machine.last_change" />
            <span v-else class="text-muted-foreground" title="Nobody changed these settings in the web UI, the API or MCP yet.">N/A</span>
          </dd>
        </dl>
      </section>
    </CardContent>
  </Card>
  <NetworkSettingsDialog
    :machine="machineToChange"
    :machines="machines ?? []"
    @close="machineToChange = null"
    @requested="load"
  />
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Network settings" card: every control-plane machine's
 * addresses and ports, what still moves after a change of them, the edits of its config
 * file that nobody applied, and what became of the last change. While a change is open the
 * card asks often, and takes the silence of the restarting control plane for what it is.
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import axios from 'axios'
import { Loader2, Settings2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import NetworkSettingsDialog from '@/components/NetworkSettingsDialog.vue'
import NetworkSettingsLastChange from '@/components/NetworkSettingsLastChange.vue'
import NetworkTransitionSteps from '@/components/NetworkTransitionSteps.vue'
import { useAuthStore } from '@/stores/auth'
import { apiFailureOf, controlPlaneDidNotAnswer, type ApiFailure } from '@/utils/error'
import {
  API_TLS_MODE_LABELS,
  NETWORK_SETTINGS_PATH,
  NETWORK_SETTING_FIELDS,
  isOpenChange,
  type MachineNetworkSettings,
  type NetworkSettingName,
  type NetworkSettingsView,
} from '@/utils/networkSettings'

const TRANSITION_HINT =
  'What still moves until only the settings above are in use, step by step. A new address or port works beside the one before until then.'
const PREVIOUS_NODE_PORT_HINT =
  'After a change of the port inference nodes connect to, the port before stays open until every one has moved, and a few minutes more. Keep it open in the firewall until then.'
const PREVIOUS_ADMIN_PORT_HINT =
  'After a change of the web UI port made here, the port before stays open until somebody signs in on the new one. So a firewall that blocks the new port locks nobody out.'
const EDITS_HINT =
  'Settings that somebody edited in the config file on the machine and did not apply. They take effect at the next start of the control plane, with sudo onprem-ai-ctl config apply on the machine, or with a change made here, which asks first.'
const PERMISSION_REASON =
  'Changing these settings needs the permission settings:write, which your account does not hold. An administrator gives an account a role under Configuration → Access → Users.'

const POLL_DURING_A_CHANGE_MILLISECONDS = 2000
const POLL_DURING_A_TRANSITION_MILLISECONDS = 5000
const POLL_MILLISECONDS = 30000
/** A start may take 10 minutes to become healthy, and so may the start that takes the
 * change back (HealthTimeout of onprem-ai-ctl); after both the silence is a failure. */
const RESTART_GRACE_MILLISECONDS = 22 * 60 * 1000

/** A change ended: the addresses other cards show may have moved. */
const emit = defineEmits<{ changed: [] }>()

const auth = useAuthStore()
const machines = ref<MachineNetworkSettings[] | null>(null)
const failure = ref<ApiFailure | null>(null)
const restarting = ref(false)
const machineToChange = ref<MachineNetworkSettings | null>(null)
let silentSince: number | null = null
let pollHandle: number | null = null
let unmounted = false

const changing = computed(() => (machines.value ?? []).some((machine) => isOpenChange(machine.last_change)))

const inTransition = computed(() => (machines.value ?? []).some((machine) => machine.transition !== null))

function pollMilliseconds(): number {
  if (changing.value) return POLL_DURING_A_CHANGE_MILLISECONDS
  return inTransition.value ? POLL_DURING_A_TRANSITION_MILLISECONDS : POLL_MILLISECONDS
}

function unavailableReason(machine: MachineNetworkSettings): string | null {
  if (!auth.can('settings:write')) return PERMISSION_REASON
  if (isOpenChange(machine.last_change)) return 'A change of these settings is in progress.'
  return machine.changes_unavailable_reason
}

function shownValue(machine: MachineNetworkSettings, name: NetworkSettingName): string | null {
  const value = machine.in_effect[name]
  if (value === null) return null
  return name === 'api_tls_mode' ? API_TLS_MODE_LABELS[value as keyof typeof API_TLS_MODE_LABELS] : String(value)
}

async function load(): Promise<void> {
  const wasChanging = changing.value
  try {
    const response = await axios.get<NetworkSettingsView>(NETWORK_SETTINGS_PATH)
    machines.value = response.data.control_plane_machines
    failure.value = null
    restarting.value = false
    silentSince = null
    if (wasChanging && !changing.value) emit('changed')
  } catch (error: unknown) {
    const now = Date.now()
    silentSince ??= now
    restarting.value = wasChanging && controlPlaneDidNotAnswer(error) && now - silentSince < RESTART_GRACE_MILLISECONDS
    failure.value = restarting.value
      ? null
      : apiFailureOf(error, 'The control plane did not return the network settings')
  }
  schedule()
}

function schedule(): void {
  if (unmounted) return
  if (pollHandle !== null) window.clearTimeout(pollHandle)
  pollHandle = window.setTimeout(() => void load(), pollMilliseconds())
}

onMounted(load)
onBeforeUnmount(() => {
  unmounted = true
  if (pollHandle !== null) window.clearTimeout(pollHandle)
})
</script>
