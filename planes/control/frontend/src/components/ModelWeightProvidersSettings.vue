<template>
  <!-- Configuration → Providers: where model weights are downloaded from, what each
       provider takes to download, and how the weights are verified. A tab of the
       Configuration page. -->
  <div class="flex flex-col gap-4" data-testid="model-weight-providers-settings">
    <header>
      <h2 class="flex items-center gap-2 text-xl font-semibold">
        Model Weights Providers
        <InfoHint text="Where the inference nodes download model weights from, and how each provider's weights are verified." />
      </h2>
    </header>

    <ApiFailureMessage
      v-if="loadFailure !== null"
      :failure="loadFailure"
      data-testid="providers-error"
      class="whitespace-pre-wrap rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />

    <div class="surface overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Provider</TableHead>
            <TableHead>Access</TableHead>
            <TableHead>Signature verification</TableHead>
            <TableHead class="text-right">Model weights</TableHead>
            <TableHead class="text-right">Actions</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <!-- One row with a spinner until the control plane answered. -->
          <TableRow v-if="providers === null && loadFailure === null" data-testid="providers-loading">
            <TableCell colspan="5" class="py-4 text-center">
              <Loader2 class="inline h-4 w-4 animate-spin text-muted-foreground" />
            </TableCell>
          </TableRow>
          <TableRow
            v-for="provider in providers ?? []"
            :key="provider.provider"
            :data-testid="`provider-${provider.provider}`"
          >
            <TableCell class="font-medium">
              <!-- The provider's logo, two lines high, then its name and id. -->
              <div class="flex items-center gap-5">
                <HuggingFaceLogo
                  v-if="provider.provider === 'huggingface'"
                  :label="`${provider.label} logo`"
                  class="h-8 w-8 shrink-0"
                  :data-testid="`provider-logo-${provider.provider}`"
                />
                <img
                  v-else
                  :src="providerLogo(provider.provider)"
                  :alt="`${provider.label} logo`"
                  class="h-8 w-8 shrink-0 object-contain"
                  :data-testid="`provider-logo-${provider.provider}`"
                />
                <div>
                  {{ provider.label }}
                  <div class="text-xs text-muted-foreground">{{ provider.provider }}</div>
                </div>
              </div>
            </TableCell>
            <TableCell class="text-sm" :data-testid="`provider-access-${provider.provider}`">
              <template v-if="provider.access === 'license-key'">
                <Loader2 v-if="licenseKey === null && licenseKeyFailure === null" class="h-4 w-4 animate-spin text-muted-foreground" />
                <span v-else-if="licenseKeyFailure !== null" class="text-destructive" :title="licenseKeyFailure">License key: could not be read</span>
                <span v-else>License key: {{ licenseKey ? 'configured' : 'not set' }}</span>
                <InfoHint
                  title="License key"
                  text="Public models download without a license key. A key adds the models reserved for your organization and records your downloads under your name. Set it under Configuration → General → License Key."
                />
              </template>
              <template v-else-if="provider.access === 'access-token'">
                <span>Access token: {{ provider.access_token_configured === true ? 'configured' : 'not set' }}</span>
                <InfoHint
                  title="Access token"
                  :text="`Public repositories download without an access token. A token lets the inference nodes download gated and private repositories from ${provider.label}. The account the token belongs to must have accepted the repository's terms on huggingface.co. The token is stored encrypted on the control plane and is never shown again. Set it with the Access token action of this row.`"
                />
              </template>
              <span v-else class="text-muted-foreground">None needed</span>
            </TableCell>
            <TableCell class="text-sm" :data-testid="`provider-signing-${provider.provider}`">
              <template v-if="!provider.signs_model_weights">
                <span class="text-muted-foreground">Not offered</span>
                <InfoHint title="Signature verification" :text="provider.signing_unavailable_reason ?? ''" />
              </template>
              <template v-else-if="!provider.verify_signatures">
                <span title="Weights from this provider are downloaded without signature verification">Off</span>
              </template>
              <template v-else-if="provider.sigstore_identity === null">
                <span class="text-amber-700 dark:text-amber-400">On, signer not set</span>
                <InfoHint
                  title="Downloads on hold"
                  text="Verification is on but no signer identity is set, so downloads from this provider wait until it is. Open Signing policy to set it, or turn verification off."
                />
              </template>
              <span v-else>On, signed by {{ provider.sigstore_identity }}</span>
            </TableCell>
            <TableCell class="text-right text-sm">{{ provider.model_weight_count }}</TableCell>
            <TableCell class="text-right">
              <div class="flex flex-wrap items-center justify-end gap-2">
                <Button
                  variant="outline"
                  size="sm"
                  class="gap-1.5 text-xs"
                  :disabled="provider.access !== 'access-token'"
                  :title="accessTokenActionTitle(provider)"
                  :data-testid="`provider-access-token-${provider.provider}`"
                  @click="openAccessToken(provider)"
                >
                  <KeyRound class="h-4 w-4" />
                  Access token…
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  class="gap-1.5 text-xs"
                  :disabled="!provider.signs_model_weights"
                  :title="provider.signs_model_weights ? `Signing policy of ${provider.label}` : (provider.signing_unavailable_reason ?? undefined)"
                  :data-testid="`provider-signing-policy-${provider.provider}`"
                  @click="openSigningPolicy(provider)"
                >
                  <ShieldCheck class="h-4 w-4" />
                  Signing policy…
                </Button>
              </div>
            </TableCell>
          </TableRow>
        </TableBody>
      </Table>
    </div>

    <ProviderSigningPolicyDialog
      v-model:open="signingPolicyOpen"
      :provider="signingPolicyProvider"
      @saved="providers = $event"
    />
    <ProviderAccessTokenDialog
      v-model:open="accessTokenOpen"
      :provider="accessTokenProvider"
      @saved="providers = $event"
    />
  </div>
</template>

<script setup lang="ts">
/**
 * The model weight providers (`/api/v1/settings/model-weight-providers/list`) with what
 * each takes to download (the license key, an access token stored here, or nothing)
 * and the signing policy its weights are verified with. The table and the license key
 * each read their own answer and fill their own place. Every row draws both actions:
 * the access token of a provider that takes one (Hugging Face) is stored or cleared in
 * ProviderAccessTokenDialog, and the action is disabled with its reason on the others.
 */
import { onMounted, ref } from 'vue'
import { useTheme } from '@/composables/useTheme'
import axios from 'axios'
import { KeyRound, Loader2, ShieldCheck } from 'lucide-vue-next'

import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import InfoHint from '@/components/InfoHint.vue'
import HuggingFaceLogo from '@/components/icons/HuggingFaceLogo.vue'
import ProviderAccessTokenDialog from '@/components/ProviderAccessTokenDialog.vue'
import ProviderSigningPolicyDialog from '@/components/ProviderSigningPolicyDialog.vue'
import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { apiFailureOf, formatApiErrorWithReport, type ApiFailure } from '@/utils/error'
import { fetchModelWeightProviders, type ModelWeightProviderView } from '@/utils/modelWeightProviders'

/** Null until the control plane answered. */
const { isDark } = useTheme()

/** Each provider's logo, in one color that follows the theme (Hugging Face's is the
 * inline HuggingFaceLogo). A provider without a logo of its own shows the generic
 * download mark. */
function providerLogo(provider: string): string {
  if (provider === 'onprem-ai') return isDark.value ? '/img/logos/onprem_logo_white.svg' : '/img/logos/onprem_logo_black.svg'
  return '/img/vendor-logos/ai-gateway-logo.svg'
}

const providers = ref<ModelWeightProviderView[] | null>(null)
const loadFailure = ref<ApiFailure | null>(null)
/** Whether the license key is set; null until the control plane answered. */
const licenseKey = ref<boolean | null>(null)
const licenseKeyFailure = ref<string | null>(null)

const signingPolicyOpen = ref(false)
const signingPolicyProvider = ref<ModelWeightProviderView | null>(null)

function openSigningPolicy(provider: ModelWeightProviderView): void {
  signingPolicyProvider.value = provider
  signingPolicyOpen.value = true
}

const accessTokenOpen = ref(false)
const accessTokenProvider = ref<ModelWeightProviderView | null>(null)

function openAccessToken(provider: ModelWeightProviderView): void {
  accessTokenProvider.value = provider
  accessTokenOpen.value = true
}

/** The Access token action's hover title: what it opens, or the control plane's reason
 * why this provider takes none. */
function accessTokenActionTitle(provider: ModelWeightProviderView): string | undefined {
  if (provider.access === 'access-token') return `Access token of ${provider.label}`
  return provider.access_token_unavailable_reason ?? undefined
}

async function loadProviders(): Promise<void> {
  try {
    providers.value = await fetchModelWeightProviders()
    loadFailure.value = null
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(error, 'The model weight providers could not be listed')
  }
}

async function loadLicenseKey(): Promise<void> {
  try {
    const { data } = await axios.get<{ configured: boolean }>('/api/config/license-key')
    licenseKey.value = data.configured
  } catch (error: unknown) {
    licenseKeyFailure.value = axios.isAxiosError(error) || error instanceof Error
      ? formatApiErrorWithReport(error, 'The license key status could not be read')
      : 'The license key status could not be read'
  }
}

onMounted(() => {
  void loadProviders()
  void loadLicenseKey()
})
</script>
