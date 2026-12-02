<!-- src/components/OutboundProxyCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Route class="h-5 w-5" />
        Outbound proxy
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The proxy the control plane's own outbound connections go through, and the
        destinations reached without it. Read-only: a change runs on the control
        plane's machine and restarts the control plane.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <!-- The read: spinner until the control plane answered, then its values or its
           refusal. Never a fallback value. -->
      <div v-if="loading" data-testid="outbound-proxy-loading" class="flex items-center text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <ApiFailureMessage
        v-else-if="loadFailure !== null"
        :failure="loadFailure"
        data-testid="outbound-proxy-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <template v-else-if="view !== null">
        <div class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
          <span class="text-muted-foreground">Proxy address:</span>
          <code
            data-testid="outbound-proxy-address"
            class="select-text break-all font-mono"
            title="The proxy every outbound connection of the control plane goes through. Where it needs a sign-in, the control plane shows [REDACTED] in its place."
          >{{ view.proxy_url ?? NO_PROXY_MARKER }}</code>
          <span class="text-muted-foreground">Exceptions:</span>
          <span
            data-testid="outbound-proxy-exceptions"
            class="select-text break-all"
            title="The destinations the control plane reaches without the proxy: the setting NO_PROXY in /etc/onprem-ai/control-plane/config.env."
          >{{ view.proxy_exceptions.length === 0 ? NO_EXCEPTIONS_MARKER : view.proxy_exceptions.join(', ') }}</span>
        </div>
        <p class="text-xs text-muted-foreground">Change it on the control plane's machine: set HTTPS_PROXY and NO_PROXY in /etc/onprem-ai/control-plane/config.env, then run:</p>
        <CopyValueField
          :value="view.change_command"
          label="change command"
          test-id="outbound-proxy-change-command"
          :hint="CHANGE_COMMAND_HINT"
        />
      </template>

      <!-- The check: an explicit command, so its failure stays beside the button that
           started it, complete and selectable, with its error report. -->
      <ApiFailureMessage
        v-if="checkFailure !== null"
        :failure="checkFailure"
        data-testid="outbound-proxy-check-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      />
      <div v-if="check !== null" data-testid="outbound-proxy-check-results" class="space-y-2">
        <ul class="space-y-2">
          <li
            v-for="destination in check.destinations"
            :key="destination.destination"
            class="rounded border p-2 text-xs"
            :data-testid="`outbound-proxy-check-result-${destination.destination}`"
          >
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-medium">{{ DESTINATION_LABELS[destination.destination] }}</span>
              <code class="select-text break-all font-mono text-muted-foreground">{{ destination.checked_url }}</code>
              <span
                class="inline-flex items-center gap-1 font-medium"
                :class="destination.reachable ? 'text-emerald-700 dark:text-emerald-300' : 'text-destructive'"
              >
                <Check v-if="destination.reachable" class="h-3.5 w-3.5" />
                <X v-else class="h-3.5 w-3.5" />
                <span :data-testid="`outbound-proxy-check-result-${destination.destination}-reachable`">
                  {{ destination.reachable ? 'Reachable' : 'Not reachable' }}
                </span>
              </span>
            </div>
            <p class="mt-1 select-text whitespace-pre-wrap break-words">{{ destination.message }}</p>
            <!-- The report line stays drawn whatever the check found: the id linking
                 to the report, N/A when the check succeeded and wrote none. -->
            <p
              class="mt-1"
              :data-testid="`outbound-proxy-check-result-${destination.destination}-report`"
            >
              Error report ID:
              <!-- Short form linking to the report, and a copy of the complete id:
                   the id is what an operator sends to support. -->
              <ShortUuid
                v-if="destination.error_report_id !== null"
                :uuid="destination.error_report_id"
                :to="errorReportDetailPath(destination.error_report_id)"
                :link-title="`Error report ${destination.error_report_id}: an error report was generated for this failed check; open it, or copy the id and send it to support`"
              />
              <span
                v-else
                class="font-mono"
                title="This check reached the destination and wrote no error report"
              >N/A</span>
            </p>
          </li>
        </ul>
        <!-- Every control-plane backend instance reads its own environment, so the
             answer names the one that made the checks. -->
        <p class="text-xs text-muted-foreground" data-testid="outbound-proxy-check-instance">
          Checked by control-plane backend instance <ShortUuid :uuid="check.cp_backend_instance_id" />.
        </p>
      </div>
      <div class="flex justify-end">
        <span class="inline-flex items-center gap-1">
          <Button
            variant="outline"
            size="sm"
            data-testid="outbound-proxy-check"
            :disabled="!canCheckConnections || checking"
            @click="checkDestinations"
          >
            <Loader2 v-if="checking" class="h-4 w-4 mr-2 animate-spin" aria-label="Checking the connections" />
            Check connections
          </Button>
          <InfoHint
            v-if="!canCheckConnections"
            data-testid="outbound-proxy-check-why"
            :text="CHECK_CONNECTIONS_PERMISSION_REASON"
          />
        </span>
      </div>
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "Outbound proxy" card: the forward proxy the control
 * plane's own outbound connections go through, read-only (every outbound client
 * the control plane builds takes the proxy from the control-plane backend
 * instance's own environment, which onprem-ai-ctl install writes and the control
 * plane reads at start). Everything the card shows is the control plane's answer:
 * the address with its sign-in already replaced by [REDACTED], the operator's own
 * exceptions, and the command that applies changed ones, which runs on the
 * control plane's machine. The card adds no logic of its
 * own; the check asks the control plane to check every outside destination it
 * reaches and shows what each check found.
 */
import { computed, onMounted, ref } from 'vue'
import { Check, Loader2, Route, X } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import CopyValueField from '@/components/CopyValueField.vue'
import InfoHint from '@/components/InfoHint.vue'
import ShortUuid from '@/components/ShortUuid.vue'
import { useAuthStore } from '@/stores/auth'
import { apiFailureOf, showFailureToast, type ApiFailure } from '@/utils/error'
import { errorReportDetailPath } from '@/utils/errorReports'
import {
  checkOutboundProxyDestinations,
  getOutboundProxy,
  type OutboundDestination,
  type OutboundProxyDestinationsCheck,
  type OutboundProxyView,
} from '@/utils/outboundProxyCommands'

const NO_PROXY_MARKER = 'No proxy: the control plane connects directly'
const NO_EXCEPTIONS_MARKER = 'No exceptions are saved.'
const CHANGE_COMMAND_HINT =
  'The command runs on the control plane\'s machine. It applies the config file and starts again every service whose settings changed. HTTPS_PROXY is the proxy address, with user:password@ before the host when the proxy needs a sign-in; NO_PROXY is the destinations reached without it, separated by commas. If the file does not exist yet, write into it every setting in effect that you want to keep: sudo onprem-ai-ctl doctor names the files that hold them.'
const CHECK_CONNECTIONS_PERMISSION_REASON =
  'Checking the connections needs the permission settings:write, which your account does not hold. An administrator gives an account a role under Configuration → Access → Users.'

/** The outside destinations in the operator's words, one label each: the control
 * plane's messages name them the same way. */
const DESTINATION_LABELS: Record<OutboundDestination, string> = {
  'software-release-server': 'Software release server',
  'license-server': 'License server',
  'model-storage': 'Model storage',
}

const authStore = useAuthStore()
const canCheckConnections = computed(() => authStore.can('settings:write'))

/** Null until the control plane answered. */
const view = ref<OutboundProxyView | null>(null)
const loadFailure = ref<ApiFailure | null>(null)
const loading = ref(true)
const check = ref<OutboundProxyDestinationsCheck | null>(null)
const checkFailure = ref<ApiFailure | null>(null)
const checking = ref(false)

onMounted(async () => {
  try {
    view.value = await getOutboundProxy()
  } catch (error: unknown) {
    loadFailure.value = apiFailureOf(
      error,
      'The control plane did not return the outbound proxy settings',
    )
  } finally {
    loading.value = false
  }
})

async function checkDestinations(): Promise<void> {
  checking.value = true
  checkFailure.value = null
  try {
    check.value = await checkOutboundProxyDestinations()
  } catch (error: unknown) {
    checkFailure.value = apiFailureOf(error, 'The control plane did not answer the connection check')
    showFailureToast('The connection check could not run', error)
  } finally {
    checking.value = false
  }
}
</script>
