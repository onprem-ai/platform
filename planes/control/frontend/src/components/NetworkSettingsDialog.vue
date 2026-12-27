<!-- src/components/NetworkSettingsDialog.vue -->
<template>
  <Dialog :open="machine !== null" @update:open="(open) => { if (!open) emit('close') }">
    <DialogContent v-if="shown !== null" class="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
      <DialogHeader>
        <DialogTitle>{{ requested === null ? 'Change the network settings' : 'Change of the network settings' }}</DialogTitle>
        <DialogDescription>
          <template v-if="requested === null">
            The control plane restarts with the new settings and is away for about a minute.
            If it does not become healthy with them, the machine takes the change back.
          </template>
          <template v-else>
            You can close this window. The result stays on the card.
          </template>
        </DialogDescription>
      </DialogHeader>

      <form v-if="requested === null" id="network-settings-form" class="space-y-4" @submit.prevent="save">
        <fieldset class="space-y-1">
          <legend class="text-sm font-medium">Machines</legend>
          <div
            v-for="candidate in machines"
            :key="candidate.control_plane_node_id"
            class="flex items-center gap-2 text-sm"
          >
            <input
              :id="`network-settings-machine-${candidate.control_plane_node_id}`"
              v-model="chosen"
              type="checkbox"
              class="accent-primary"
              :value="candidate.control_plane_node_id"
              :disabled="candidate.changes_unavailable_reason !== null"
              :data-testid="`network-settings-machine-${candidate.control_plane_node_id}`"
            >
            <label :for="`network-settings-machine-${candidate.control_plane_node_id}`">{{ candidate.hostname }}</label>
            <InfoHint v-if="candidate.changes_unavailable_reason !== null" :text="candidate.changes_unavailable_reason" />
          </div>
          <p class="text-xs text-muted-foreground">
            With several machines, they change one after the other. Only the fields you edit change.
          </p>
        </fieldset>

        <div class="grid grid-cols-2 gap-x-4 gap-y-3">
          <div v-for="field in NETWORK_SETTING_FIELDS" :key="field.name" class="space-y-1">
            <div class="flex items-center gap-1">
              <Label :for="`network-setting-${field.name}`">{{ field.label }}</Label>
              <InfoHint :text="field.help" :label="`About ${field.label}`" />
            </div>
            <select
              v-if="field.name === 'api_tls_mode'"
              :id="`network-setting-${field.name}`"
              v-model="form[field.name]"
              :data-testid="`network-setting-field-${field.name}`"
              class="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm"
            >
              <option value="">{{ API_TLS_MODE_LABELS['https-only'] }} (default)</option>
              <option value="https-only">{{ API_TLS_MODE_LABELS['https-only'] }}</option>
              <option value="allow-http">{{ API_TLS_MODE_LABELS['allow-http'] }}</option>
            </select>
            <Input
              v-else
              :id="`network-setting-${field.name}`"
              v-model="form[field.name]"
              :placeholder="field.default"
              :data-testid="`network-setting-field-${field.name}`"
              autocomplete="off"
              spellcheck="false"
            />
          </div>
        </div>

        <!-- Only while somebody's edits wait in a chosen machine's file. -->
        <div
          v-if="editsNotApplied.length > 0"
          data-testid="network-settings-edits"
          class="space-y-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-sm"
        >
          <p>
            Somebody edited the config file on the machine and did not apply it yet:
            <span class="select-text break-words font-mono">{{ editsNotApplied.join(', ') }}</span>.
            This change applies these edits too.
          </p>
          <label class="flex items-center gap-2">
            <input
              v-model="alsoApplyEdits"
              type="checkbox"
              class="accent-primary"
              data-testid="network-settings-also-apply-edits"
            >
            Apply these edits too
          </label>
        </div>
      </form>

      <div v-else class="space-y-3 text-sm" data-testid="network-settings-requested">
        <section v-for="entry in progress" :key="entry.hostname" class="space-y-1 text-xs">
          <h3 class="text-sm font-medium">{{ entry.hostname }}</h3>
          <NetworkSettingsLastChange :change="entry.change" />
        </section>
        <ul v-if="requested.notes.length > 0" class="list-disc space-y-1 pl-5">
          <li v-for="note in requested.notes" :key="note" class="select-text break-words">{{ note }}</li>
        </ul>
        <p v-if="newUrl !== null">
          The control plane's address with these settings:
          <a :href="newUrl" class="select-text break-all underline underline-offset-2" data-testid="network-settings-new-url">{{ newUrl }}</a>
        </p>
      </div>

      <ApiFailureMessage
        v-if="failure !== null"
        :failure="failure"
        data-testid="network-settings-change-error"
        class="rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <DialogFooter>
        <Button v-if="requested !== null" @click="emit('close')">Close</Button>
        <template v-else>
          <Button variant="outline" :disabled="busy" @click="emit('close')">Cancel</Button>
          <Button
            type="submit"
            form="network-settings-form"
            data-testid="network-settings-save"
            :disabled="busy || notReadyReason !== null"
          >
            <Loader2 v-if="busy" class="mr-2 h-4 w-4 animate-spin" />
            Change and restart
          </Button>
          <span class="flex items-center">
            <InfoHint v-if="notReadyReason !== null" data-testid="network-settings-save-why" :text="notReadyReason" />
          </span>
        </template>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Changes the addresses and ports of one or several control-plane machines. The fields
 * start with what the machine's config file sets, and only the edited ones are sent; the
 * control plane and the machine check them. Afterwards it shows what each machine makes of
 * the change, what else to do, and where the control plane answers then.
 */
import { computed, reactive, ref, watch } from 'vue'
import axios from 'axios'
import { Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import NetworkSettingsLastChange from '@/components/NetworkSettingsLastChange.vue'
import { Button } from '@/components/ui/button'
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  API_TLS_MODE_LABELS,
  CHANGE_NETWORK_SETTINGS_PATH,
  NETWORK_SETTING_FIELDS,
  type MachineNetworkSettings,
  type NetworkSettingName,
  type RequestedNetworkSettingsChange,
} from '@/utils/networkSettings'

type Form = Record<NetworkSettingName, string>

const props = defineProps<{
  /** The machine the dialog was opened for; null while it is closed. */
  machine: MachineNetworkSettings | null
  machines: MachineNetworkSettings[]
}>()
const emit = defineEmits<{ close: []; requested: [] }>()

function formOf(machine: MachineNetworkSettings | null): Form {
  const values = {} as Form
  for (const { name } of NETWORK_SETTING_FIELDS) {
    values[name] = String(machine?.in_config_file?.[name] ?? '')
  }
  return values
}

const shown = ref<MachineNetworkSettings | null>(null)
const form = reactive<Form>(formOf(null))
let before: Form = formOf(null)
const chosen = ref<string[]>([])
const alsoApplyEdits = ref(false)
const requested = ref<RequestedNetworkSettingsChange | null>(null)
const failure = ref<ApiFailure | null>(null)
const busy = ref(false)

watch(() => props.machine, (machine) => {
  if (machine === null) return
  shown.value = machine
  before = formOf(machine)
  Object.assign(form, before)
  chosen.value = [machine.control_plane_node_id]
  alsoApplyEdits.value = false
  requested.value = null
  failure.value = null
}, { immediate: true })

const editedSettings = computed(() => {
  const settings: Partial<Record<NetworkSettingName, string | null>> = {}
  for (const { name } of NETWORK_SETTING_FIELDS) {
    const value = String(form[name]).trim()
    if (value !== before[name]) settings[name] = value === '' ? null : value
  }
  return settings
})

const editsNotApplied = computed(() => {
  const names = props.machines
    .filter((machine) => chosen.value.includes(machine.control_plane_node_id))
    .flatMap((machine) => machine.edits_not_applied)
  return [...new Set(names)]
})

const notReadyReason = computed(() => {
  if (chosen.value.length === 0) return 'Choose a machine.'
  if (Object.keys(editedSettings.value).length === 0) return 'Edit a setting first.'
  if (editsNotApplied.value.length > 0 && !alsoApplyEdits.value) {
    return 'Agree to apply the edits in the config file too.'
  }
  return null
})

/** The change as each machine last reported it, once the card read it again. */
const progress = computed(() => (requested.value?.control_plane_machines ?? []).map((entry) => {
  const current = props.machines.find(
    (machine) => machine.control_plane_node_id === entry.control_plane_node_id,
  )?.last_change
  return {
    hostname: entry.hostname,
    change: current?.change_id === entry.change.change_id ? current : entry.change,
  }
}))

const newUrl = computed(() => {
  const url = requested.value?.control_plane_url_after_change ?? null
  return url === window.location.origin ? null : url
})

async function save(): Promise<void> {
  if (notReadyReason.value !== null) return
  busy.value = true
  failure.value = null
  try {
    const response = await axios.post<RequestedNetworkSettingsChange>(CHANGE_NETWORK_SETTINGS_PATH, {
      control_plane_node_ids: chosen.value,
      settings: editedSettings.value,
      also_apply_edits: editsNotApplied.value,
    })
    requested.value = response.data
    emit('requested')
  } catch (error: unknown) {
    failure.value = apiFailureOf(error, 'The control plane did not take the change')
  } finally {
    busy.value = false
  }
}
</script>
