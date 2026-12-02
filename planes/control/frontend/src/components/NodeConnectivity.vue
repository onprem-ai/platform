<!-- src/components/NodeConnectivity.vue -->
<template>
  <!-- The connectivity box. Every connection the node opens
       goes to one control-plane address, so the address is
       one line, followed by the fallback line. The
       connections themselves stay separate (each can fail
       on its own), so each keeps its status mark, with its
       phase and complete reason in the mark's tooltip. The
       Control-plane mark is the control plane's own session
       view (a node cannot report over a stream that is
       down); the other marks read the node's connection
       reports. -->
  <div
    class="rounded-md border p-3 text-xs"
    :data-testid="`node-connectivity-${node.inference_node_id}`"
  >
    <div class="mb-2 font-medium text-foreground">Connectivity:</div>
    <div class="grid min-w-0 gap-x-3 gap-y-1">
      <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`control-plane-address-${node.inference_node_id}`"
      >
        <span
          class="text-muted-foreground"
          title="The control-plane address this server connects to. All of its connections to the control plane use this one address."
        >Control plane address</span>
        <span
          class="truncate font-mono text-muted-foreground/80"
          :title="connectionEndpointLabel(node.management_connection)"
        >{{ connectionEndpointLabel(node.management_connection) }}</span>
      </div>
      <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`control-plane-address-fallback-${node.inference_node_id}`"
      >
        <!-- The control plane's sentence when the node runs
             through an address it used before; always drawn,
             the absence marker while it runs through an
             announced address. -->
        <span
          class="text-muted-foreground"
          title="Whether this server reaches the control plane through an address it used before, because the control-plane address for inference nodes could not be reached."
        >Fallback address</span>
        <span
          class="min-w-0 break-words text-muted-foreground/80"
          :title="node.control_plane_address_fallback ?? 'Connected through an address the control plane announces, or not connected.'"
        >{{ node.control_plane_address_fallback ?? 'N/A' }}</span>
      </div>
      <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`node-connections-${node.inference_node_id}`"
      >
        <span
          class="text-muted-foreground"
          title="The separate connections this server holds to the control plane. Hover a mark for its state and, when it failed, the reason."
        >Connections</span>
        <span class="flex min-w-0 flex-wrap gap-x-3 gap-y-1">
          <span
            :title="node.operator_connection_status.label"
            :data-testid="`connection-control-plane-${node.inference_node_id}`"
          >Control plane <span
            class="font-medium"
            :class="nodeStatusMarkClass(node.operator_connection_status.status)"
          >{{ nodeStatusMark(node.operator_connection_status.status) }}</span></span>
          <span
            :title="connectionPhaseTitle(node.inference_gateway_connection)"
            :data-testid="`connection-api-gateway-${node.inference_node_id}`"
          >API gateway <span
            class="font-medium"
            :class="connectionPhaseMarkClass(node.inference_gateway_connection)"
          >{{ connectionPhaseMark(node.inference_gateway_connection) }}</span></span>
          <span
            :title="connectionPhaseTitle(node.victoria_metrics_connection)"
            :data-testid="`connection-metrics-${node.inference_node_id}`"
          >Metrics <span
            class="font-medium"
            :class="connectionPhaseMarkClass(node.victoria_metrics_connection)"
          >{{ connectionPhaseMark(node.victoria_metrics_connection) }}</span></span>
          <span
            :title="connectionPhaseTitle(node.file_transfers_connection)"
            :data-testid="`connection-file-transfers-${node.inference_node_id}`"
          >File transfers <span
            class="font-medium"
            :class="connectionPhaseMarkClass(node.file_transfers_connection)"
          >{{ connectionPhaseMark(node.file_transfers_connection) }}</span></span>
        </span>
      </div>
    </div>
    <!-- Where this node sits on the network. The LAN address
         is what the control plane saw its connection come
         from; the public address is what the license server
         saw. Both are for identifying the machine, never
         addresses anything connects to. The hostname above them is what
         the node reports on every connection. -->
    <div class="mt-3 grid min-w-0 gap-x-3 gap-y-1 border-t pt-2">
        <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`node-hostname-${node.inference_node_id}`"
      >
        <span
          class="text-muted-foreground"
          title="The hostname this server reports each time it connects. The server is shown by it unless it has a nickname."
        >Hostname</span>
        <span class="truncate font-mono text-muted-foreground/80">{{ node.hostname }}</span>
      </div>
      <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`observed-lan-address-${node.inference_node_id}`"
      >
        <span
          class="text-muted-foreground"
          title="The address this server's connection comes from, as the control plane sees it. Behind port forwarding or a load balancer this can be that device's address."
        >LAN address</span>
        <span class="truncate font-mono text-muted-foreground/80">{{ node.observed_lan_address ?? 'Not connected' }}</span>
      </div>
      <div
        class="grid grid-cols-[minmax(11rem,max-content)_minmax(0,1fr)] items-baseline gap-x-3"
        :data-testid="`observed-public-address-${node.inference_node_id}`"
      >
        <span
          class="text-muted-foreground"
          title="The address the internet sees for this server's outbound traffic, as the license server observed it. For identifying the machine and for firewall rules; nothing connects to it."
        >Public address</span>
        <span
          class="truncate font-mono text-muted-foreground/80"
          :title="node.observed_public_address ? `Observed ${formatObservedAt(node.observed_public_address.observed_at)}` : 'The server has not reached the license server, for example because it has no internet access.'"
        >{{ node.observed_public_address ? `${node.observed_public_address.address} (observed ${formatObservedAt(node.observed_public_address.observed_at)})` : 'Not observed' }}</span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * The connectivity box of one inference node: the control-plane address it dials, the
 * fallback, each of its connections with its mark and, in the mark's tooltip, its phase
 * and complete reason, and where the node sits on the network. Shown on the node's
 * machine tab and in the dialog its connection badge opens, so both read the same.
 *
 * A connection the node has never opened (a file transfer connection before the first
 * transfer: DISCONNECTED) is drawn as "not used yet", never as a failure.
 */
import type { InferenceNodeOverview } from '@/stores/liveStats'
import type { InferenceNodeConnectionReport } from '@/types'

defineProps<{ node: InferenceNodeOverview }>()

const connectionPhaseLabel = (phase: string | undefined): string => {
  switch (phase) {
    case 'CONNECTION_PHASE_CONNECTED': return 'Connected'
    case 'CONNECTION_PHASE_CONNECTING': return 'Connecting'
    case 'CONNECTION_PHASE_FAILED': return 'Failed'
    case 'CONNECTION_PHASE_DISCONNECTED': return 'Not used yet, or closed'
    default: return 'Not reported'
  }
}

// The Control-plane row reads the control plane's own session view -- a node cannot
// report over a stream that is down -- so its mark comes from the connection status
// the control plane computes; the other rows read the node's connection reports. A
// broken connection carries the red; a connection that is not there is a muted fact.
const nodeStatusMark = (status: string | undefined): string => {
  switch (status) {
    case 'connected': return '✓'
    case 'degraded': return '✓'
    case 'reconnecting': return '…'
    case 'updating': return '…'
    case 'update_failed': return '✗'
    case 'disconnected': return '✗'
    case 'lost': return '✗'
    default: return '--'
  }
}

const nodeStatusMarkClass = (status: string | undefined): string => {
  switch (status) {
    case 'connected': return 'text-emerald-600'
    case 'degraded': return 'text-emerald-600'
    case 'reconnecting': return 'text-amber-600'
    case 'updating': return 'text-sky-600'
    case 'update_failed': return 'text-destructive'
    case 'disconnected': return 'text-muted-foreground'
    case 'lost': return 'text-destructive'
    default: return 'text-muted-foreground'
  }
}

// A retry after a failure (CONNECTING with an error) is a failure the node is
// recovering from, so it carries the failure's mark, not the neutral "connecting".
const connectionPhaseMark = (connection: InferenceNodeConnectionReport | null | undefined): string => {
  switch (connection?.phase) {
    case 'CONNECTION_PHASE_CONNECTED': return '✓'
    case 'CONNECTION_PHASE_CONNECTING': return connection.error ? '✗' : '…'
    case 'CONNECTION_PHASE_FAILED': return '✗'
    case 'CONNECTION_PHASE_DISCONNECTED': return '--'
    default: return '--'
  }
}

const connectionPhaseMarkClass = (connection: InferenceNodeConnectionReport | null | undefined): string => {
  switch (connection?.phase) {
    case 'CONNECTION_PHASE_CONNECTED': return 'text-emerald-600'
    case 'CONNECTION_PHASE_CONNECTING': return connection.error ? 'text-destructive' : 'text-amber-600'
    case 'CONNECTION_PHASE_FAILED': return 'text-destructive'
    default: return 'text-muted-foreground'
  }
}

// The tooltip behind a row: the phase in words, the failure reason appended when the
// report carries one.
const connectionPhaseTitle = (connection: InferenceNodeConnectionReport | null | undefined): string => {
  const label = connectionPhaseLabel(connection?.phase)
  return connection?.error ? `${label}: ${connection.error.message}` : label
}

// The address the connection dials, exactly as the node reported it; an unreported
// endpoint is named, never a blank.
const connectionEndpointLabel = (connection: InferenceNodeConnectionReport | null | undefined): string =>
  connection?.endpoint || 'Not reported'

function formatObservedAt(observedAt: string): string {
  return new Date(observedAt).toLocaleString()
}
</script>
