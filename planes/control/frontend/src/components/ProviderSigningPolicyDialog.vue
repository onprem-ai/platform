<!-- src/components/ProviderSigningPolicyDialog.vue -->
<template>
  <Dialog :open="open" @update:open="emitOpen">
    <DialogContent class="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>Signing policy: {{ provider?.label }}</DialogTitle>
        <DialogDescription>
          How the model weights from {{ provider?.label }} are verified. Your choice: with
          verification on, every weight is checked against the signer identity below;
          downloads wait until it is set. With verification off, weights are downloaded
          without signature verification.
        </DialogDescription>
      </DialogHeader>
      <form class="flex flex-col gap-4" @submit.prevent="submit">
        <label class="flex cursor-pointer items-center justify-between gap-4 rounded-md border p-3 text-sm">
          <span>
            Verify weight signatures
            <span class="block text-xs text-muted-foreground">
              {{ verify ? 'Checked against the signer below' : 'Downloaded without signature verification' }}
            </span>
          </span>
          <Switch v-model="verify" data-testid="signing-policy-verify" />
        </label>
        <FormField
          v-slot="{ inputId }"
          label="Signer identity"
          hint="Required when verification is on: the exact name the signing certificate carries (a URL or an email). OnPrem AI signs its models as https://onprem.ai/signing/model-weights."
        >
          <Input
            :id="inputId"
            v-model="identity"
            data-testid="signing-policy-identity"
            placeholder="https://onprem.ai/signing/model-weights"
          />
        </FormField>
        <!-- What the check trusts: the certificate authorities built into the inference
             node's release, the control plane's answer, read only. -->
        <div class="flex flex-col gap-1 text-sm" data-testid="signing-policy-trust">
          Checked against
          <span v-if="trust === null && trustFailure === null" class="py-1">
            <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="signing-policy-trust-loading" />
          </span>
          <ApiFailureMessage
            v-else-if="trustFailure !== null"
            :failure="trustFailure"
            data-testid="signing-policy-trust-error"
            class="text-xs text-destructive select-text whitespace-pre-wrap break-words"
          />
          <ul v-else class="flex flex-col gap-1">
            <li
              v-for="authority in trust ?? []"
              :key="authority.sha256_fingerprint"
              class="flex items-center gap-1 rounded-md border bg-muted/40 px-3 py-2"
              data-testid="signing-policy-trust-authority"
            >
              <ShieldCheck class="h-4 w-4 shrink-0 text-muted-foreground" />
              <span>
                {{ authority.common_name }}
                <span class="text-xs text-muted-foreground">
                  · built into the inference node · valid until {{ calendarDate(authority.valid_until) }}
                </span>
              </span>
              <InfoHint
                title="Certificate authority"
                :text="`${authority.common_name}${authority.organization ? ` (${authority.organization})` : ''}. Valid from ${calendarDate(authority.valid_from)} until ${calendarDate(authority.valid_until)}. SHA-256 fingerprint: ${authority.sha256_fingerprint}. Every inference node checks that a model's signing certificate chains to it; a new release of the inference node software brings a change.`"
              />
            </li>
          </ul>
        </div>
        <!-- The issuer only applies to certificates from an online sign-in (OIDC); OnPrem
             AI's own certificates carry none, so the field stays one step away. -->
        <details class="text-sm" :open="issuer.trim() !== ''" data-testid="signing-policy-advanced">
          <summary class="cursor-pointer text-muted-foreground">
            Advanced: signatures made with an online sign-in (OIDC)
          </summary>
          <FormField
            v-slot="{ inputId }"
            class="mt-2"
            label="Signer issuer"
            hint="The OIDC issuer the signing certificate names, such as a CI workflow's. Leave it empty for OnPrem AI models: their certificates carry no issuer, and an issuer here makes every download from this provider fail."
          >
            <Input :id="inputId" v-model="issuer" data-testid="signing-policy-issuer" />
          </FormField>
        </details>
        <p
          v-if="verify && identity.trim() === ''"
          data-testid="signing-policy-hold-note"
          class="rounded-md border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
        >
          Verification is on but no signer identity is set, so downloads from this
          provider are on hold until it is. Save one below, or turn verification off.
        </p>
        <ApiFailureMessage v-if="errorMessage !== null" :failure="errorMessage" class="text-sm text-destructive select-text whitespace-pre-wrap break-words" data-testid="signing-policy-error" />
        <DialogFooter>
          <Button type="button" variant="outline" @click="emitOpen(false)">Cancel</Button>
          <Button type="submit" :disabled="saving" data-testid="signing-policy-save">
            {{ saving ? 'Saving…' : 'Save policy' }}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The signing policy dialog of Configuration → Providers: the operator's choice for one
 * model weight provider, stated as one whole policy.
 *
 * The policy is an operator decision, and the dialog presents it as one: verification on with the signer identity it requires (and an optional issuer),
 * or verification off with the consequence named -- never a judgment about which
 * choice is acceptable on which kind of deployment. An on-policy without an identity
 * is stored as deliberately incomplete (the backend's own semantics): the hold note
 * says what that does, and saving it stays possible so an operator can stage the
 * policy before the signer value arrives.
 */
import { ref, watch } from 'vue'
import { toast } from 'vue-sonner'
import { Loader2, ShieldCheck } from 'lucide-vue-next'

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
import { Switch } from '@/components/ui/switch'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import FormField from '@/components/FormField.vue'
import InfoHint from '@/components/InfoHint.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  fetchModelSigningTrust,
  updateModelWeightProviderSigningPolicy,
  type ModelSigningCertificateAuthority,
  type ModelWeightProviderView,
} from '@/utils/modelWeightProviders'

const props = defineProps<{
  open: boolean
  /** The provider whose policy is edited; null while no dialog is open. */
  provider: ModelWeightProviderView | null
}>()

const emit = defineEmits<{
  'update:open': [value: boolean]
  /** Every provider as it is after the change. */
  saved: [providers: ModelWeightProviderView[]]
}>()

const verify = ref(true)
const identity = ref('')
const issuer = ref('')
const saving = ref(false)
const errorMessage = ref<ApiFailure | null>(null)
/** Null until the control plane answered. */
const trust = ref<ModelSigningCertificateAuthority[] | null>(null)
const trustFailure = ref<ApiFailure | null>(null)

/** "Nov 1, 2046" from the control plane's timestamp. */
function calendarDate(moment: string): string {
  return new Date(moment).toLocaleDateString('en-US', { year: 'numeric', month: 'short', day: 'numeric' })
}

async function loadTrust(): Promise<void> {
  try {
    trust.value = await fetchModelSigningTrust()
    trustFailure.value = null
  } catch (error: unknown) {
    trustFailure.value = apiFailureOf(error, 'What model signatures are checked against could not be read')
  }
}

/** The form follows the provider whenever the dialog opens for one. */
watch(
  () => [props.open, props.provider] as const,
  ([open, provider]) => {
    if (open && provider !== null) {
      verify.value = provider.verify_signatures
      identity.value = provider.sigstore_identity ?? ''
      issuer.value = provider.sigstore_issuer ?? ''
      errorMessage.value = null
      if (trust.value === null) void loadTrust()
    }
  },
  { immediate: true },
)

function emitOpen(value: boolean): void {
  if (!value) {
    errorMessage.value = null
  }
  emit('update:open', value)
}

function textOrNull(value: string): string | null {
  const trimmed = value.trim()
  return trimmed === '' ? null : trimmed
}

async function submit(): Promise<void> {
  const provider = props.provider
  if (provider === null) return
  saving.value = true
  errorMessage.value = null
  try {
    const providers = await updateModelWeightProviderSigningPolicy({
      provider: provider.provider,
      verify_signatures: verify.value,
      sigstore_identity: textOrNull(identity.value),
      sigstore_issuer: textOrNull(issuer.value),
    })
    toast.success(`Signing policy saved for ${provider.label}.`)
    emit('update:open', false)
    emit('saved', providers)
  } catch (error: unknown) {
    errorMessage.value = apiFailureOf(error, `The signing policy for ${provider.label} could not be saved`)
  } finally {
    saving.value = false
  }
}
</script>
