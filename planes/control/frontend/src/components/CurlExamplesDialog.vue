<template>
  <Dialog :open="isOpen" @update:open="(val: boolean) => { if (!val) close() }">
    <DialogContent class="max-w-2xl max-h-[85vh] overflow-y-auto">
      <Button
        variant="ghost"
        size="icon"
        class="absolute right-4 top-4 h-7 w-7 rounded-sm opacity-70 hover:opacity-100"
        @click="close()"
      >
        <X class="h-4 w-4" />
        <span class="sr-only">Close</span>
      </Button>
      <DialogHeader>
        <DialogTitle>API Usage Example</DialogTitle>
        <DialogDescription>
          Curl commands for calling this model through the API gateway.
        </DialogDescription>
      </DialogHeader>

      <!-- The key comes two ways: pasted (works for every key) or picked from the
           stored-secret keys (administrators only -- reading a stored copy back is
           the reveal command). Either way it lives in this page's memory only, and
           the copies carry it. -->
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label for="curl-example-api-key">API gateway key (optional)</Label>
          <button
            v-if="pastedApiKey"
            type="button"
            class="text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
            @click="clearPastedApiKey"
          >
            Clear
          </button>
        </div>
        <div class="relative">
          <Input
            id="curl-example-api-key"
            v-model="pastedApiKey"
            :type="showPastedApiKey ? 'text' : 'password'"
            placeholder="onprem-gw-…  paste one of your keys"
            autocomplete="off"
            spellcheck="false"
            class="pr-9 font-mono text-xs"
          />
          <Button
            variant="ghost"
            size="icon"
            class="absolute right-0 top-0 h-full w-9"
            :title="showPastedApiKey ? 'Hide key' : 'Show key'"
            tabindex="-1"
            @click="showPastedApiKey = !showPastedApiKey"
          >
            <EyeOff v-if="showPastedApiKey" class="h-4 w-4" />
            <Eye v-else class="h-4 w-4" />
          </Button>
        </div>
        <!-- The stored-secret keys, offered to administrators only, because reading a
             stored copy back is the reveal command and an administrator's act. -->
        <select
          v-if="auth.can('api-gateway-keys:reveal')"
          id="curl-example-stored-key"
          aria-label="Stored API key"
          class="h-8 w-full rounded-md border border-input bg-background px-2 text-sm disabled:opacity-60"
          :value="selectedStoredKeyId"
          :disabled="storedKeyOptions.length === 0"
          @change="onStoredKeyPick"
        >
          <option value="" disabled>
            {{
              storedKeyOptions.length === 0
                ? 'No keys with a stored secret'
                : '…or pick a stored key'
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
        <p class="text-xs text-muted-foreground">
          Paste a key{{ auth.can('api-gateway-keys:reveal') ? ' or pick a stored one' : '' }} to copy ready-to-run
          commands. It is held in this page's memory only -- never stored -- and is gone
          when you reload.
        </p>
      </div>

      <!-- Grid children default to min-width: auto, which lets long lines widen the
           tabs past the dialog instead of scrolling. -->
      <Tabs :default-value="hasPassthroughApi ? 'custom' : 'openai'" class="w-full min-w-0">
        <TabsList :class="hasPassthroughApi ? 'grid w-full grid-cols-3' : 'grid w-full grid-cols-2'">
          <TabsTrigger value="openai">OpenAI</TabsTrigger>
          <TabsTrigger value="anthropic">Anthropic</TabsTrigger>
          <TabsTrigger v-if="hasPassthroughApi" value="custom">Custom API</TabsTrigger>
        </TabsList>

        <TabsContent value="openai" class="min-w-0 space-y-2 mt-3">
          <div class="flex items-center justify-between">
            <h3 class="text-sm font-medium">OpenAI compatible</h3>
            <Button
              variant="ghost"
              size="icon"
              class="h-7 w-7"
              title="Copy curl"
              @click="copyToClipboard(openaiCurl, openaiCopyMessage)"
            >
              <Copy class="h-3.5 w-3.5" />
            </Button>
          </div>
          <CodeBlock :value="openaiCurl" :line-numbers="false" />
        </TabsContent>

        <TabsContent value="anthropic" class="min-w-0 space-y-2 mt-3">
          <div class="flex items-center justify-between">
            <h3 class="text-sm font-medium">Anthropic compatible</h3>
            <Button
              variant="ghost"
              size="icon"
              class="h-7 w-7"
              title="Copy curl"
              @click="copyToClipboard(anthropicCurl, anthropicCopyMessage)"
            >
              <Copy class="h-3.5 w-3.5" />
            </Button>
          </div>
          <CodeBlock :value="anthropicCurl" :line-numbers="false" />
        </TabsContent>

        <!-- The request the platform's smoke test sends to this model's passthrough API:
             the full API gateway path, the headers it needs, the body. The gateway routes
             it by its path, because a multipart or binary body cannot carry a model
             field. -->
        <TabsContent v-if="hasPassthroughApi" value="custom" class="min-w-0 space-y-2 mt-3">
          <div class="flex items-center justify-between">
            <h3 class="text-sm font-medium">
              Custom API
              <span class="font-mono text-xs text-muted-foreground">
                {{ passthroughSmokeTest?.method }} {{ passthroughSmokeTest?.path }}
              </span>
            </h3>
            <Button
              variant="ghost"
              size="icon"
              class="h-7 w-7"
              title="Copy curl"
              @click="copyToClipboard(customApiCurl, customApiCopyMessage)"
            >
              <Copy class="h-3.5 w-3.5" />
            </Button>
          </div>
          <CodeBlock :value="customApiCurl" :line-numbers="false" />
          <p class="text-xs text-muted-foreground">
            A <code class="font-mono">-F name=@file</code> part uploads a file from the
            directory you run curl in: the deploy profile's sample file has that name.
          </p>
        </TabsContent>
      </Tabs>

      <p class="border-t pt-4 text-xs text-muted-foreground">
        The API gateway requires an API gateway key on every request: send it as
        <code class="font-mono">Authorization: Bearer &lt;key&gt;</code> on the OpenAI-compatible
        path, or <code class="font-mono">x-api-key: &lt;key&gt;</code> on the Anthropic path. Keys
        are created on the APIs page and shown once -- paste one above, or pick one whose
        secret is stored, to copy commands that run as-is.
      </p>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * Curl examples for one model name, against the paths the API gateway really serves.
 *
 * Both commands are ONE line, on purpose. Backslash-newline continuations read nicely
 * and die in transit: more than one paste path flattens the newlines, the shell then
 * reads a glued "\\-H" argument, and what reaches the gateway is a GET with no headers
 * and no body -- a real failure a user hit with the multi-line form. A single line
 * survives every clipboard, chat message, and SSH hop there is. The JSON stays compact
 * for the same reason; nothing interpolated can carry a single quote (model names are
 * pattern-validated, keys are url-safe tokens), so the shell quoting holds.
 *
 * Both tabs appear for every model because both are true for every routable name: the
 * gateway routes `/v1/chat/completions` and `/v1/messages` by the `model` value in the
 * request body, translating between the two protocols when the engine speaks only one
 * of them. There is no per-route schema claim to consult, and none is needed.
 *
 * The key in each example is the one the operator pasted, the one an administrator
 * picked from the stored-secret keys, or a placeholder when neither is present. Key
 * lists never return secrets -- a list that did would let anyone who can read the
 * page use every key -- so a working value comes either from the operator, who has
 * it from the key's creation response, or from the per-key reveal of a stored copy,
 * which is an administrator's act. What the page holds lives in this component's
 * module scope: it survives the dialog closing and page navigation until the browser
 * reloads, and is never written to any storage.
 */

import { computed, ref } from 'vue'
import { Copy, Eye, EyeOff, X } from 'lucide-vue-next'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { copyToClipboard } from '@/utils/clipboard'
import { showFailureToast } from '@/utils/error'
import CodeBlock from '@/components/CodeBlock.vue'
import { useApiKeys } from '@/composables/useApiKeys'
import { useAuthStore } from '@/stores/auth'
import type { PlaygroundPassthroughSmokeTest } from '@/composables/usePlaygroundModels'

const isOpen = ref(false)
const modelName = ref('')
const gatewayBaseUrl = ref('')

/** The request the platform's smoke test sends to this model's passthrough API, as the
 * control plane rendered it (its path is the full API gateway path), or null when the
 * model declares none: a custom-API tab for a model without a custom API would be an
 * empty tab, and one with an invented request would be a curl that fails. */
const passthroughSmokeTest = ref<PlaygroundPassthroughSmokeTest | null>(null)

const hasPassthroughApi = computed(() => passthroughSmokeTest.value !== null)

// Module scope, deliberately: the pasted key outlives one dialog opening (an operator
// copies the OpenAI example, switches tabs, copies the Anthropic one) and survives
// navigation, because the hosting page is kept alive. It is memory and nothing else --
// no storage write, and a reload clears it. A picked stored key takes the same seat.
const pastedApiKey = ref('')
const showPastedApiKey = ref(false)

const auth = useAuthStore()
// The service keys too: the playground's own stored key is one of them.
const { apiKeys, fetchApiKeys, revealApiSecret } = useApiKeys(
  ref({ includeRevoked: false, includeSystem: true }),
)
const selectedStoredKeyId = ref('')

/** What the picker offers: active keys whose administrator opted in to a copy. */
const storedKeyOptions = computed(() =>
  apiKeys.value.filter((key) => key.secret_stored && key.revoked_at === null),
)

function clearPastedApiKey(): void {
  pastedApiKey.value = ''
  selectedStoredKeyId.value = ''
}

async function onStoredKeyPick(event: Event): Promise<void> {
  const keyId = (event.target as HTMLSelectElement).value
  if (keyId === '') return
  selectedStoredKeyId.value = keyId
  try {
    const revealed = await revealApiSecret(keyId)
    // The revealed value takes the same seat a paste does, so every tab's example
    // and every copy reads one source of truth.
    pastedApiKey.value = revealed.key
  } catch (error: unknown) {
    showFailureToast('Could not read the stored secret', error)
    selectedStoredKeyId.value = ''
  }
}

const PLACEHOLDER_API_KEY = '<YOUR_API_KEY>'

/** The key the copied commands carry: the operator's, or the placeholder they replace. */
const apiKeyForExamples = computed(
  () => (pastedApiKey.value.trim() || PLACEHOLDER_API_KEY),
)

const openaiCopyMessage = computed(() =>
  pastedApiKey.value.trim()
    ? 'OpenAI curl copied, with your API gateway key'
    : 'OpenAI curl copied (placeholder key -- paste or pick one above)',
)

const customApiCopyMessage = computed(() =>
  pastedApiKey.value.trim()
    ? 'Custom API curl copied, with your API gateway key'
    : 'Custom API curl copied (placeholder key -- paste or pick one above)',
)

const customApiCurl = computed(() => {
  const smokeTest = passthroughSmokeTest.value
  if (smokeTest === null) return ''
  const base = gatewayBaseUrl.value.replace(/\/$/, '')
  let curl = `curl -X ${smokeTest.method} ${base}${smokeTest.path}`
  curl += ` -H "Authorization: Bearer ${apiKeyForExamples.value}"`
  for (const [name, value] of Object.entries(smokeTest.headers)) {
    curl += ` -H "${name}: ${value}"`
  }
  if (smokeTest.multipart !== null) {
    // A multipart form: curl sets the Content-Type with the boundary itself. A file
    // part names the file by its base name, for the operator to have at hand; the
    // deploy profile's sample stays in the control plane.
    for (const part of smokeTest.multipart) {
      curl +=
        part.file !== null
          ? ` -F "${part.name}=@${part.filename};type=${part.content_type}"`
          : ` -F "${part.name}=${part.value}"`
    }
  } else if (smokeTest.body !== null && Object.keys(smokeTest.body).length > 0) {
    curl += ` -d '${JSON.stringify(smokeTest.body)}'`
  }
  return curl
})

const anthropicCopyMessage = computed(() =>
  pastedApiKey.value.trim()
    ? 'Anthropic curl copied, with your API gateway key'
    : 'Anthropic curl copied (placeholder key -- paste or pick one above)',
)

const openaiCurl = computed(() => {
  const base = gatewayBaseUrl.value.replace(/\/$/, '')
  return `curl ${base}/v1/chat/completions -H "Authorization: Bearer ${apiKeyForExamples.value}" -H "Content-Type: application/json" -d '{"model":"${modelName.value}","max_tokens":1024,"messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"Hello!"}]}'`
})

const anthropicCurl = computed(() => {
  const base = gatewayBaseUrl.value.replace(/\/$/, '')
  return `curl ${base}/v1/messages -H "x-api-key: ${apiKeyForExamples.value}" -H "Content-Type: application/json" -H "anthropic-version: 2023-06-01" -d '{"model":"${modelName.value}","max_tokens":1024,"system":"You are a helpful assistant.","messages":[{"role":"user","content":"Hello!"}]}'`
})

function openDialog(
  routingModelId: string,
  baseUrl: string,
  smokeTest: PlaygroundPassthroughSmokeTest | null = null,
) {
  modelName.value = routingModelId
  gatewayBaseUrl.value = baseUrl
  passthroughSmokeTest.value = smokeTest
  isOpen.value = true
  // The picker only exists where the reveal it depends on is allowed, and a fresh
  // open deserves a fresh list: a key revoked since the last open must not be
  // offered, and a newly stored one must appear.
  if (auth.can('api-gateway-keys:reveal')) void fetchApiKeys()
}

function close() {
  isOpen.value = false
}

defineExpose({ openDialog })
</script>
