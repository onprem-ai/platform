<!-- src/components/ReplicaRemovalSettingsCard.vue -->
<template>
  <Card data-testid="card-replica-removal">
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Timer class="h-5 w-5" />
        Replica removal
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        A replica that is removed stops taking requests first. Then the requests already
        running on it may finish, for at most this time, before it stops. Longer keeps
        long streamed answers whole, and holds the replica's GPUs that much longer.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <div class="space-y-2">
        <Label for="replica-removal-request-grace-seconds">Time for running requests to finish</Label>
        <div class="flex items-center gap-2">
          <Input
            id="replica-removal-request-grace-seconds"
            v-model="graceSeconds"
            type="number"
            min="0"
            :max="settings?.maximum_replica_removal_request_grace_seconds"
            data-testid="replica-removal-request-grace-seconds"
            :placeholder="settings === null ? '' : String(settings.default_replica_removal_request_grace_seconds)"
            :disabled="settings === null"
          />
          <span class="text-sm text-muted-foreground">seconds</span>
          <Loader2
            v-if="settings === null && loadFailure === null"
            class="h-4 w-4 animate-spin text-muted-foreground"
            aria-label="Loading"
            data-testid="replica-removal-loading"
          />
        </div>
        <p class="text-xs text-muted-foreground" data-testid="replica-removal-in-use">
          <template v-if="settings !== null">
            Sent to every inference node: {{ settings.replica_removal_request_grace_seconds_sent_to_inference_nodes }} seconds. Empty
            uses the default of {{ settings.default_replica_removal_request_grace_seconds }};
            0 stops without waiting; at most {{ settings.maximum_replica_removal_request_grace_seconds }}.
          </template>
          <Loader2
            v-else-if="loadFailure === null"
            class="inline h-3 w-3 animate-spin"
            aria-label="Loading"
          />
          <template v-else>N/A</template>
        </p>
      </div>

      <!-- A failed read, or the control plane's refusal, complete and selectable. -->
      <ApiFailureMessage
        v-if="loadFailure !== null || saveFailure !== null"
        :failure="(saveFailure ?? loadFailure)!"
        data-testid="replica-removal-settings-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />

      <div class="flex items-center justify-end gap-2">
        <Button
          data-testid="save-replica-removal-settings"
          :disabled="saving || settings === null"
          @click="save"
        >
          <Loader2 v-if="saving || (settings === null && loadFailure === null)" class="mr-2 h-4 w-4 animate-spin" aria-label="Loading" />
          Save replica removal
        </Button>
        <DisabledReason
          :reason="loadFailure !== null ? 'The current setting could not be read, so saving would overwrite it unseen. Reload the page.' : null"
          test-id="replica-removal-save-disabled-reason"
        />
      </div>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Replica removal" section: how long a removed replica's
 * running requests may take to finish before its inference node stops it.
 *
 * An empty field means the default, which is a placeholder and never a value: typing
 * the default in would store it, and the control plane would stop following its own
 * default. The default, the maximum and the value in use come from the control
 * plane's answer; the range check is the control plane's, and its refusal is shown
 * as it came.
 */
import { onMounted, ref } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Loader2, Timer } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'

/** Mirrors the control plane's `ReplicaRemovalSettingsView`. */
interface ReplicaRemovalSettings {
  replica_removal_request_grace_seconds: number | null
  default_replica_removal_request_grace_seconds: number
  maximum_replica_removal_request_grace_seconds: number
  replica_removal_request_grace_seconds_sent_to_inference_nodes: number
}

const REPLICA_REMOVAL_SETTINGS_PATH = '/api/config/replica-removal'

// null until the control plane answered: the field, the line under it and the save
// button show that they are loading until then, never a fallback value.
const settings = ref<ReplicaRemovalSettings | null>(null)
const loadFailure = ref<ApiFailure | null>(null)
const saveFailure = ref<ApiFailure | null>(null)
const saving = ref(false)
// An `<input type="number">` bound with v-model hands back a number once the operator
// types, and the empty string when the field is cleared.
const graceSeconds = ref<string | number>('')

function apply(answer: ReplicaRemovalSettings): void {
  settings.value = answer
  graceSeconds.value =
    answer.replica_removal_request_grace_seconds === null
      ? ''
      : String(answer.replica_removal_request_grace_seconds)
}

onMounted(async () => {
  try {
    const response = await axios.get<ReplicaRemovalSettings>(REPLICA_REMOVAL_SETTINGS_PATH)
    apply(response.data)
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(error, 'The control plane did not return the replica removal setting')
  }
})

async function save(): Promise<void> {
  if (settings.value === null) return
  saveFailure.value = null
  const trimmed = String(graceSeconds.value).trim()
  const value = trimmed === '' ? null : Number(trimmed)
  if (value !== null && !Number.isInteger(value)) {
    saveFailure.value = localFailure('The time must be a whole number of seconds, or empty for the default.')
    return
  }
  saving.value = true
  try {
    const response = await axios.put<ReplicaRemovalSettings>(REPLICA_REMOVAL_SETTINGS_PATH, {
      replica_removal_request_grace_seconds: value,
    })
    apply(response.data)
    toast.success('Replica removal setting saved. Every inference node receives it now.')
  } catch (error: unknown) {
    saveFailure.value = apiFailureOf(error, 'The control plane did not accept the replica removal setting')
  } finally {
    saving.value = false
  }
}
</script>
