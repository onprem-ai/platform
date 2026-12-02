<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-md">
      <DialogHeader>
        <DialogTitle>Software update channel</DialogTitle>
        <DialogDescription>
          Which releases the software update offer shows, for this control plane and every
          inference node.
        </DialogDescription>
      </DialogHeader>
      <div class="space-y-2" data-testid="software-update-channel">
        <Label for="software-update-channel">Channel</Label>
        <select
          id="software-update-channel"
          v-model="softwareUpdateChannel"
          data-testid="software-update-channel-select"
          class="flex h-9 w-full rounded-md border border-input bg-transparent px-3 py-1 text-sm"
          :disabled="systemConfig === null"
        >
          <option value="stable">Stable releases only</option>
          <option value="rc">Release candidates (rc)</option>
        </select>
        <p class="text-xs text-muted-foreground">
          Stable offers the latest promoted release; release candidates offer the newest
          candidate for testing before promotion.
        </p>
        <ApiFailureMessage
          v-if="loadError !== null"
          :failure="loadError"
          class="select-text whitespace-pre-wrap break-words text-xs text-destructive"
          data-testid="software-update-channel-error"
        />
      </div>
      <DialogFooter>
        <Button variant="outline" @click="emit('update:open', false)">Cancel</Button>
        <Button
          data-testid="software-update-channel-save"
          :disabled="systemConfig === null || saving || softwareUpdateChannel === systemConfig.software_update_channel"
          @click="save"
        >
          <Loader2 v-if="saving" class="h-4 w-4 mr-2 animate-spin" />
          Save
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The software update channel: which releases the update offer shows, for this
 * control plane and every inference node. Stored with the timezone in the control
 * plane's system settings (PUT /api/config/system), so the timezone is sent back as
 * read. Opened from the Updates page's menu.
 */
import { ref, watch } from 'vue'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { Loader2 } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{
  (event: 'update:open', value: boolean): void
  /** The channel was saved: the offer depends on it. */
  (event: 'saved'): void
}>()

/** The control plane's system settings (GET /api/config/system). */
interface SystemConfig {
  timezone: string
  software_update_channel: string
}
const systemConfig = ref<SystemConfig | null>(null)
const softwareUpdateChannel = ref('stable')
const saving = ref(false)
const loadError = ref<ApiFailure | null>(null)

async function load(): Promise<void> {
  systemConfig.value = null
  loadError.value = null
  try {
    const response = await axios.get<SystemConfig>('/api/config/system')
    systemConfig.value = response.data
    softwareUpdateChannel.value = response.data.software_update_channel
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The software update channel could not be read.')
  }
}

async function save(): Promise<void> {
  if (systemConfig.value === null) return
  saving.value = true
  try {
    const response = await axios.put<SystemConfig>('/api/config/system', {
      timezone: systemConfig.value.timezone,
      software_update_channel: softwareUpdateChannel.value,
    })
    systemConfig.value = response.data
    toast.success('Software update channel saved.')
    emit('saved')
    emit('update:open', false)
  } catch (error) {
    showFailureToast('The software update channel was not saved', error, 'The control plane did not answer.')
  } finally {
    saving.value = false
  }
}

// Read the stored channel every time the dialog opens: another administrator may
// have changed it.
watch(() => props.open, (open) => { if (open) void load() }, { immediate: true })
</script>
