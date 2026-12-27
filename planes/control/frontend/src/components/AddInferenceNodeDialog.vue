<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="max-w-2xl">
      <DialogHeader>
        <DialogTitle>{{ title }}</DialogTitle>
        <DialogDescription>{{ description }}</DialogDescription>
      </DialogHeader>

      <!-- min-w-0 on this, the dialog grid's direct child: grid children
           default to min-width auto, and a long command line would widen the
           dialog instead of scrolling inside the editor. -->
      <div class="min-w-0 space-y-4">
        <ApiFailureMessage
          v-if="joinTokenError"
          :failure="joinTokenError"
          class="rounded-md border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive"
        />

        <div class="space-y-2">
          <div class="flex items-center justify-between gap-3">
            <h3 class="text-sm font-medium">{{ commandHeading }}</h3>
            <div class="flex items-center gap-1.5">
              <Tooltip v-if="copyDisabledReason !== null">
                <TooltipTrigger as-child>
                  <button
                    type="button"
                    class="inline-flex text-muted-foreground transition-colors hover:text-foreground"
                    :aria-label="copyDisabledReason"
                    data-testid="join-command-copy-disabled-reason"
                  >
                    <Info class="h-3.5 w-3.5" />
                  </button>
                </TooltipTrigger>
                <TooltipContent class="max-w-xs">{{ copyDisabledReason }}</TooltipContent>
              </Tooltip>
              <Button
                variant="outline"
                size="sm"
                class="h-7 shrink-0 gap-1.5 px-2 text-xs"
                :title="`Copy the ${commandNoun}`"
                :disabled="copyDisabledReason !== null"
                @click="copyCommand"
              >
                <Copy class="h-3.5 w-3.5" />
                Copy
              </Button>
            </div>
          </div>

          <div class="min-w-0" data-testid="join-command">
            <CodeBlock :value="commandText" :line-numbers="false" />
          </div>

          <div class="flex items-start justify-between gap-4 rounded-md border p-3">
            <div class="space-y-1">
              <Label for="join-command-outbound-proxy" class="text-xs font-medium">
                Use the control plane's outbound proxy
              </Label>
              <p class="text-xs leading-relaxed text-muted-foreground">
                For a machine behind the same proxy: the first line sets the proxy, and the
                installer saves it. Replace &lt;user&gt; and &lt;password&gt;, when the
                proxy asks for them. For another proxy, change the line.
              </p>
            </div>
            <div class="flex items-center gap-1.5">
              <InfoHint
                v-if="proxyDisabledReason !== null"
                data-testid="join-command-outbound-proxy-why"
                :text="proxyDisabledReason"
              />
              <Switch
                id="join-command-outbound-proxy"
                :model-value="throughProxy"
                :disabled="proxyDisabledReason !== null"
                data-testid="join-command-outbound-proxy"
                @update:model-value="(chosen: boolean) => { proxyChosen = chosen }"
              />
            </div>
          </div>

          <p class="text-xs leading-relaxed text-muted-foreground" data-testid="join-token-validity">
            {{ validityText }}
          </p>

          <p class="text-xs leading-relaxed text-muted-foreground">
            {{ commandExplanation }}
            The command names the address of every control-plane machine
            (<template v-for="(address, index) in joinToken?.management_addresses ?? []" :key="address.control_plane_node_id"><template v-if="index > 0">, </template><span class="font-mono" data-testid="join-management-address">{{ address.management_address }}</span> for {{ address.hostname }}</template>).
            The machine checks each one before it joins, joins through the first that
            works, and later connects to any of them.
          </p>
        </div>
      </div>

      <div class="flex justify-end gap-2 border-t pt-4">
        <div class="flex items-center gap-1.5">
          <Tooltip v-if="generateDisabledReason !== null">
            <TooltipTrigger as-child>
              <button
                type="button"
                class="inline-flex text-muted-foreground transition-colors hover:text-foreground"
                :aria-label="generateDisabledReason"
                data-testid="generate-join-token-disabled-reason"
              >
                <Info class="h-3.5 w-3.5" />
              </button>
            </TooltipTrigger>
            <TooltipContent class="max-w-xs">{{ generateDisabledReason }}</TooltipContent>
          </Tooltip>
          <Button
            variant="outline"
            :disabled="generateDisabledReason !== null"
            @click="generateJoinToken"
          >
            <RefreshCw class="h-3.5 w-3.5" />
            Generate new token
          </Button>
        </div>
        <Button variant="outline" @click="emit('update:open', false)">Close</Button>
      </div>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Copy, Info, RefreshCw } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import InfoHint from '@/components/InfoHint.vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import CodeBlock from '@/components/CodeBlock.vue'
import { copyToClipboard } from '@/utils/clipboard'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  createInferenceNodeJoinToken,
  type InferenceNodeJoinToken,
} from '@/utils/inferenceNodeCommands'

const props = defineProps<{
  open: boolean
  /** The removed inference node being added back, by its display name; null adds a new
   * machine. Adding back shows the connect command, a new machine the install command. */
  addBackNodeName?: string | null
}>()

const emit = defineEmits<{
  'update:open': [value: boolean]
}>()

// A new token every time the dialog opens: opening it again never cancels an earlier
// token, so two operators adding two machines at once do not break each other.
const joinToken = ref<InferenceNodeJoinToken | null>(null)
const joinTokenError = ref<ApiFailure | null>(null)
const loading = ref(false)
const expired = ref(false)
let expiryTimer: ReturnType<typeof setTimeout> | null = null

const addingBack = computed(() => (props.addBackNodeName ?? null) !== null)

const title = computed(() =>
  addingBack.value ? `Add back ${props.addBackNodeName}` : 'Add an inference node',
)

const description = computed(() =>
  addingBack.value
    ? 'Run the connect command below on the machine that was removed. If the machine '
      + 'still holds its identity (its key and certificate), the command brings it back as '
      + 'the same inference node, with its history, its configuration and its downloaded '
      + 'models. If it no longer does (it was uninstalled, or reset with --reset-identity), '
      + 'the command is refused: add it as a new inference node with Add Inference Node, '
      + 'and if this page then shows that it matches the removed one, confirm the match.'
    : 'Run the install command below on the machine that has the GPUs. It installs the '
      + 'inference node software and joins this control plane; its card appears on this '
      + 'page as soon as it is connected.',
)

// On by default where the control plane has a proxy: a machine in the same network
// usually needs it too, and the plain command is one click away.
const proxyChosen = ref(true)

const proxyDisabledReason = computed<string | null>(() => {
  if (addingBack.value) return 'This inference node keeps the outbound proxy saved on its machine.'
  if (loading.value) return 'The join token is still being created.'
  if (joinToken.value === null) return 'There is no command: the control plane did not create a join token.'
  if (joinToken.value.install_command_with_outbound_proxy === null) {
    return 'This control plane has no outbound proxy.'
  }
  return null
})

const throughProxy = computed(() => proxyDisabledReason.value === null && proxyChosen.value)

const commandNoun = computed(() => (addingBack.value ? 'connect command' : 'install command'))
const commandHeading = computed(() =>
  addingBack.value ? 'Connect the removed inference node' : 'Install on the new inference node',
)
const commandExplanation = computed(() =>
  addingBack.value
    ? 'It needs root on that machine and uses the inference node software already installed there. '
      + 'Software before release 5.10.9 knows the first option as --control-plane-gateway-address: '
      + 'write that name in its place.'
    : 'It asks for sudo once on that machine, for the steps that need root, and installs the latest release as a service.',
)

const formatTime = (iso: string): string =>
  new Date(iso).toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' })

const commandText = computed(() => {
  if (loading.value) return 'Creating a join token...'
  if (joinToken.value === null) return 'No command: the control plane did not create a join token.'
  if (expired.value) {
    return `The join token in this ${commandNoun.value} expired at ${formatTime(joinToken.value.expires_at)}. `
      + 'Generate a new token to get a new command.'
  }
  if (addingBack.value) return joinToken.value.connect_command
  return throughProxy.value && joinToken.value.install_command_with_outbound_proxy !== null
    ? joinToken.value.install_command_with_outbound_proxy
    : joinToken.value.install_command
})

const validityText = computed(() => {
  if (joinToken.value === null) return 'Valid until: N/A'
  const until = formatTime(joinToken.value.expires_at)
  return expired.value
    ? `Expired at ${until}. A join token is valid for 15 minutes and adds one inference node.`
    : `Valid until ${until}. The join token in it is valid for 15 minutes and adds one inference node.`
})

const copyDisabledReason = computed<string | null>(() => {
  if (loading.value) return 'The join token is still being created.'
  if (joinToken.value === null) return 'There is no command to copy: the control plane did not create a join token.'
  if (expired.value) return 'The join token in this command expired. Generate a new token first.'
  return null
})

const generateDisabledReason = computed<string | null>(() => {
  if (loading.value) return 'A join token is being created.'
  if (joinToken.value !== null && !expired.value) {
    return `The current join token is valid until ${formatTime(joinToken.value.expires_at)}.`
  }
  return null
})

const clearExpiryTimer = (): void => {
  if (expiryTimer !== null) {
    clearTimeout(expiryTimer)
    expiryTimer = null
  }
}

const watchExpiry = (token: InferenceNodeJoinToken): void => {
  clearExpiryTimer()
  const remaining = new Date(token.expires_at).getTime() - Date.now()
  expired.value = remaining <= 0
  if (!expired.value) {
    expiryTimer = setTimeout(() => {
      expired.value = true
      expiryTimer = null
    }, remaining)
  }
}

const generateJoinToken = async (): Promise<void> => {
  loading.value = true
  joinTokenError.value = null
  try {
    const token = await createInferenceNodeJoinToken()
    joinToken.value = token
    watchExpiry(token)
  } catch (error: unknown) {
    joinToken.value = null
    clearExpiryTimer()
    joinTokenError.value = apiFailureOf(error, 'The control plane did not create a join token')
  } finally {
    loading.value = false
  }
}

watch(
  () => props.open,
  (open) => {
    if (open) {
      void generateJoinToken()
    } else {
      clearExpiryTimer()
    }
  },
  { immediate: true },
)

onBeforeUnmount(clearExpiryTimer)

const copyCommand = (): void => {
  if (copyDisabledReason.value !== null) return
  void copyToClipboard(commandText.value, `${addingBack.value ? 'Connect' : 'Install'} command copied`)
}
</script>
