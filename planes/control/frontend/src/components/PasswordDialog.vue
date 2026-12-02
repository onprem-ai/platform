<!-- src/components/PasswordDialog.vue -->
<template>
  <!-- A new password, typed twice: the account menu's "Change my password" (with the
       current password, when the account has one) and the Users card's "Set password". -->
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-md">
      <DialogHeader>
        <DialogTitle>{{ title }}</DialogTitle>
        <DialogDescription>{{ description }}</DialogDescription>
      </DialogHeader>
      <form class="space-y-3" data-testid="password-dialog-form" @submit.prevent="submit">
        <div v-if="askCurrentPassword" class="space-y-1">
          <Label for="password-dialog-current">Current password</Label>
          <Input
            id="password-dialog-current"
            v-model="currentPassword"
            type="password"
            autocomplete="current-password"
            data-testid="password-dialog-current"
          />
        </div>
        <div class="space-y-1">
          <Label for="password-dialog-new">New password</Label>
          <Input
            id="password-dialog-new"
            v-model="newPassword"
            type="password"
            autocomplete="new-password"
            data-testid="password-dialog-new"
          />
        </div>
        <div class="space-y-1">
          <Label for="password-dialog-confirmation">New password again</Label>
          <Input
            id="password-dialog-confirmation"
            v-model="confirmation"
            type="password"
            autocomplete="new-password"
            data-testid="password-dialog-confirmation"
          />
        </div>
        <p
          v-if="mismatch"
          class="text-xs text-destructive"
          role="alert"
          data-testid="password-dialog-mismatch"
        >
          The two new passwords are not the same. Type the same password in both fields.
        </p>
        <!-- The control plane's refusal, complete, with its error report when it wrote one. -->
        <ApiFailureMessage
          v-if="failure !== null"
          :failure="failure"
          data-testid="password-dialog-error"
          class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
        />
        <DialogFooter>
          <Button type="button" variant="outline" :disabled="busy" @click="emit('update:open', false)">
            Cancel
          </Button>
          <Button type="submit" data-testid="password-dialog-submit" :disabled="busy">
            <Loader2 v-if="busy" class="h-4 w-4 mr-2 animate-spin" />
            {{ submitLabel }}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The form both password commands share. The caller runs the command (`submitPassword`)
 * and the control plane checks the password rules; this dialog only compares the two
 * typed copies, which the control plane never sees, and shows the control plane's
 * refusal in full. It closes itself when the command succeeded.
 */
import { ref, watch } from 'vue'
import { Loader2 } from 'lucide-vue-next'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

const props = defineProps<{
  open: boolean
  title: string
  description: string
  submitLabel: string
  /** Whether the current password is asked for (the account has one). */
  askCurrentPassword: boolean
  /** The command; its rejection is shown in the dialog. */
  submitPassword: (currentPassword: string | null, newPassword: string) => Promise<void>
  /** The sentence that leads the refusal, such as "The password was not changed". */
  failureLead: string
}>()

const emit = defineEmits<{ 'update:open': [open: boolean] }>()

const currentPassword = ref('')
const newPassword = ref('')
const confirmation = ref('')
const mismatch = ref(false)
const busy = ref(false)
const failure = ref<ApiFailure | null>(null)

// Every opening starts empty: no password stays in the page after the dialog closed.
watch(
  () => props.open,
  () => {
    currentPassword.value = ''
    newPassword.value = ''
    confirmation.value = ''
    mismatch.value = false
    failure.value = null
  },
)

async function submit(): Promise<void> {
  mismatch.value = newPassword.value !== confirmation.value
  failure.value = null
  if (mismatch.value) return
  busy.value = true
  try {
    await props.submitPassword(
      props.askCurrentPassword ? currentPassword.value : null,
      newPassword.value,
    )
    emit('update:open', false)
  } catch (error: unknown) {
    failure.value = apiFailureOf(error, props.failureLead)
  } finally {
    busy.value = false
  }
}
</script>
