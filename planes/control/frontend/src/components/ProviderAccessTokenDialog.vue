<!-- src/components/ProviderAccessTokenDialog.vue -->
<template>
  <Dialog :open="open" @update:open="emitOpen">
    <DialogContent class="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Access token: {{ provider?.label }}</DialogTitle>
        <DialogDescription>
          Public repositories download without an access token. A token lets the inference
          nodes download gated and private repositories from {{ provider?.label }}. The
          token is stored encrypted on the control plane and is never shown again.
        </DialogDescription>
      </DialogHeader>
      <form class="flex flex-col gap-4" @submit.prevent="save">
        <!-- Whether a token is stored now: the control plane's answer, never the token. -->
        <p class="rounded-md border bg-muted/40 px-3 py-2 text-sm" data-testid="access-token-state">
          {{ stored
            ? 'An access token is stored. Saving a new one replaces it.'
            : 'No access token is stored.' }}
        </p>
        <FormField
          v-slot="{ inputId }"
          label="Access token"
          hint="A token of an account on huggingface.co with read access. To download a gated repository, that account must have accepted the repository's terms on huggingface.co. The field is always empty when this dialog opens: a stored token is never shown again."
        >
          <Input
            :id="inputId"
            v-model="accessToken"
            type="password"
            autocomplete="off"
            spellcheck="false"
            data-testid="access-token-input"
          />
        </FormField>
        <ApiFailureMessage
          v-if="errorMessage !== null"
          :failure="errorMessage"
          class="text-sm text-destructive select-text whitespace-pre-wrap break-words"
          data-testid="access-token-error"
        />
        <DialogFooter class="gap-2 sm:space-x-0">
          <Button
            type="button"
            variant="outline"
            class="sm:mr-auto"
            :disabled="!stored || busy"
            :title="stored ? `Remove the stored access token of ${provider?.label}` : `No access token is stored for ${provider?.label}, so there is none to clear`"
            data-testid="access-token-clear"
            @click="clear"
          >
            {{ clearing ? 'Clearing…' : 'Clear token' }}
          </Button>
          <Button type="button" variant="outline" @click="emitOpen(false)">Cancel</Button>
          <Button type="submit" :disabled="accessToken === '' || busy" data-testid="access-token-save">
            {{ saving ? 'Saving…' : 'Save' }}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The access token dialog of Configuration → Providers: stores, replaces or clears the
 * access token of one model weight provider that takes one (Hugging Face), so the
 * inference nodes can download its gated and private repositories.
 *
 * The control plane stores the token encrypted and never answers it again; it answers
 * only whether one is stored (`access_token_configured`). So the field is never
 * prefilled, and what was typed is dropped whenever the dialog opens or closes. Both
 * actions are always drawn: Save is disabled while the field is empty, Clear token
 * while no token is stored, each also while a request is running.
 */
import { computed, ref, watch } from 'vue'
import { toast } from 'vue-sonner'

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
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import FormField from '@/components/FormField.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  clearModelWeightProviderAccessToken,
  setModelWeightProviderAccessToken,
  type ModelWeightProviderView,
} from '@/utils/modelWeightProviders'

const props = defineProps<{
  open: boolean
  /** The provider whose access token is edited; null while no dialog is open. */
  provider: ModelWeightProviderView | null
}>()

const emit = defineEmits<{
  'update:open': [value: boolean]
  /** Every provider as it is after the change. */
  saved: [providers: ModelWeightProviderView[]]
}>()

/** What the operator typed; never a stored token, which the control plane does not answer. */
const accessToken = ref('')
const saving = ref(false)
const clearing = ref(false)
const errorMessage = ref<ApiFailure | null>(null)

const busy = computed(() => saving.value || clearing.value)
/** Whether the control plane answered that a token is stored for this provider. */
const stored = computed(() => props.provider?.access_token_configured === true)

/** The typed token lives only while the dialog is open: dropped on open and on close. */
watch(
  () => props.open,
  () => {
    accessToken.value = ''
    errorMessage.value = null
  },
  { immediate: true },
)

function emitOpen(value: boolean): void {
  emit('update:open', value)
}

async function save(): Promise<void> {
  const provider = props.provider
  if (provider === null || accessToken.value === '' || busy.value) return
  saving.value = true
  errorMessage.value = null
  try {
    const providers = await setModelWeightProviderAccessToken({
      provider: provider.provider,
      access_token: accessToken.value,
    })
    toast.success(`Access token saved for ${provider.label}.`)
    emit('update:open', false)
    emit('saved', providers)
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(error, `The access token for ${provider.label} could not be saved`)
  } finally {
    saving.value = false
  }
}

async function clear(): Promise<void> {
  const provider = props.provider
  if (provider === null || busy.value) return
  clearing.value = true
  errorMessage.value = null
  try {
    const providers = await clearModelWeightProviderAccessToken({ provider: provider.provider })
    toast.success(`Access token cleared for ${provider.label}.`)
    emit('update:open', false)
    emit('saved', providers)
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(error, `The access token for ${provider.label} could not be cleared`)
  } finally {
    clearing.value = false
  }
}
</script>
