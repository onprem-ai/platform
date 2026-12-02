<template>
  <div class="flex flex-wrap items-end gap-4 rounded-md border bg-muted/20 p-3">
    <div class="flex min-w-48 flex-col gap-1.5">
      <Label for="playground-endpoint">Gateway endpoint</Label>
      <select
        id="playground-endpoint"
        class="h-8 rounded-md border border-input bg-background px-2 text-sm"
        :value="selectedEndpointType ?? ''"
        @change="onEndpointChange"
      >
        <option v-if="options.length === 0" value="" disabled>
          No gateway URL configured
        </option>
        <option v-for="option in options" :key="option.type" :value="option.type">
          {{ option.label }}
        </option>
      </select>
      <!-- Only when no endpoint is reachable: the page's own reason, which
           names the detection failure when there was one. Never rendered
           beside a working dropdown. -->
      <p v-if="configurationError" class="text-xs text-destructive">
        {{ configurationError }}
      </p>
    </div>

    <div class="relative flex w-64 flex-col gap-1.5">
      <div class="flex items-center justify-between">
        <Label for="playground-api-key">API gateway key</Label>
        <button
          v-if="pastedApiKey"
          type="button"
          class="text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
          @click="clearKey"
        >
          Clear
        </button>
      </div>
      <div class="relative">
        <input
          id="playground-api-key"
          :type="showKey ? 'text' : 'password'"
          class="h-8 w-full rounded-md border border-input bg-background pr-9 pl-2 font-mono text-xs"
          autocomplete="off"
          spellcheck="false"
          :value="pastedApiKey"
          @input="onKeyInput"
        />
        <button
          type="button"
          class="absolute right-0 top-0 flex h-full w-9 items-center justify-center text-muted-foreground hover:text-foreground"
          :title="showKey ? 'Hide key' : 'Show key'"
          tabindex="-1"
          @click="showKey = !showKey"
        >
          <EyeOff v-if="showKey" class="h-4 w-4" />
          <Eye v-else class="h-4 w-4" />
        </button>
      </div>
    </div>

    <!-- The stored-secret keys, offered to administrators only: the reveal command is
         one, so the offer cannot widen past who can use it. Keys without a stored
         copy stay paste-only; an empty list says so instead of hiding the reason. -->
    <div v-if="auth.can('api-gateway-keys:reveal')" class="flex min-w-56 flex-col gap-1.5">
      <Label for="playground-stored-key">Stored keys</Label>
      <select
        id="playground-stored-key"
        class="h-8 rounded-md border border-input bg-background px-2 text-sm disabled:opacity-60"
        :value="selectedStoredKeyId"
        :disabled="storedKeyOptions.length === 0"
        @change="onStoredKeyPick"
      >
        <option value="" disabled>
          {{
            storedKeyOptions.length === 0
              ? 'No keys with a stored secret'
              : 'Pick a stored key'
          }}
        </option>
        <option
          v-for="key in storedKeyOptions"
          :key="key.api_gateway_key_id"
          :value="key.api_gateway_key_id"
        >
          {{ key.name }} ({{ key.key_prefix }}…)
        </option>
      </select>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * The playground's gateway connection: which URL to hit, and the key to hit it with.
 *
 * The key comes two ways. Pasting works for every key and remains the path for any
 * key whose secret was never stored -- lists never return secrets, so the working
 * value can only come from the operator, who has it from the key's creation
 * response. Picking works only for keys made with "Store API secret value" and only
 * for administrators, because reading a stored copy back is the reveal command and
 * an administrator's act: the pick reveals the chosen key on demand and the value
 * lands in the same place a paste does.
 *
 * Either way, what the page holds is memory and nothing else -- no storage write,
 * and a reload clears it. The pasted key is module scope on purpose: it outlives a
 * panel switch (an operator runs the transcription model, then the chat model,
 * without re-pasting).
 */

import { computed, onMounted, ref } from 'vue'
import { Eye, EyeOff } from 'lucide-vue-next'
import { Label } from '@/components/ui/label'
import { useApiKeys } from '@/composables/useApiKeys'
import { useAuthStore } from '@/stores/auth'
import { showFailureToast } from '@/utils/error'
import type {
  PlaygroundGatewayEndpointOption,
  PlaygroundGatewayEndpointType,
} from '@/components/playground/playground-gateway-context'

const props = defineProps<{
  selectedEndpointType: PlaygroundGatewayEndpointType | null
  endpointOptions: PlaygroundGatewayEndpointOption[]
  configurationError: string | null
}>()

const emit = defineEmits<{
  'update:selectedEndpointType': [value: PlaygroundGatewayEndpointType | null]
  'update:pastedApiKey': [value: string]
}>()

const auth = useAuthStore()
// The service keys too: the playground's own stored key is one of them.
const { apiKeys, fetchApiKeys, revealApiSecret } = useApiKeys(
  ref({ includeRevoked: false, includeSystem: true }),
)

// Module scope, deliberately: the key in use outlives a panel switch (an operator
// runs the transcription model, then the chat model, without re-pasting). It is
// memory and nothing else -- no storage write, and a reload clears it.
const pastedApiKey = ref('')
const showKey = ref(false)
const selectedStoredKeyId = ref('')

const options = computed(() => props.endpointOptions)

/** What the dropdown offers: active keys whose administrator opted in to a copy. */
const storedKeyOptions = computed(() =>
  apiKeys.value.filter((key) => key.secret_stored && key.revoked_at === null),
)

onMounted(async () => {
  // The offer exists only where the reveal it depends on is allowed.
  if (!auth.can('api-gateway-keys:reveal')) return
  await fetchApiKeys()
  // The playground's own key, when an administrator made one with a stored
  // secret, takes its seat on its own: the page opens ready to run, not
  // waiting on a dropdown. The name carries 'playground' wherever its
  // creator put it (the service keys are 'service-playground'); a
  // hand-paste or another pick still replaces it.
  const playgroundKey = storedKeyOptions.value.find((key) =>
    key.name.toLowerCase().includes('playground'),
  )
  if (playgroundKey) await selectStoredKey(playgroundKey.api_gateway_key_id)
})

function onEndpointChange(event: Event): void {
  const value = (event.target as HTMLSelectElement).value
  emit('update:selectedEndpointType', value === '' ? null : (value as PlaygroundGatewayEndpointType))
}

function onKeyInput(event: Event): void {
  pastedApiKey.value = (event.target as HTMLInputElement).value
  // A hand-paste replaces whatever a pick put there; the dropdown returns to rest.
  selectedStoredKeyId.value = ''
  emit('update:pastedApiKey', pastedApiKey.value)
}

async function selectStoredKey(keyId: string): Promise<void> {
  selectedStoredKeyId.value = keyId
  try {
    const revealed = await revealApiSecret(keyId)
    // The revealed value takes the same seat a paste does, so every panel and the
    // code examples read one source of truth.
    pastedApiKey.value = revealed.key
    emit('update:pastedApiKey', revealed.key)
  } catch (error: unknown) {
    showFailureToast('Could not read the stored secret', error)
    selectedStoredKeyId.value = ''
  }
}

async function onStoredKeyPick(event: Event): Promise<void> {
  const keyId = (event.target as HTMLSelectElement).value
  if (keyId === '') return
  await selectStoredKey(keyId)
}

function clearKey(): void {
  pastedApiKey.value = ''
  selectedStoredKeyId.value = ''
  emit('update:pastedApiKey', '')
}
</script>
