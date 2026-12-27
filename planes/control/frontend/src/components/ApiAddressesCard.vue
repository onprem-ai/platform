<!-- src/components/ApiAddressesCard.vue -->
<template>
  <Card>
    <CardHeader>
      <CardTitle class="flex items-center gap-2">
        <Globe class="h-5 w-5" />
        API addresses
      </CardTitle>
      <p class="text-sm text-muted-foreground">
        The addresses API clients reach each control plane machine at. Every machine
        serves the same models.
      </p>
    </CardHeader>
    <CardContent class="space-y-4">
      <p
        v-if="error !== null"
        data-testid="api-addresses-error"
        class="select-text whitespace-pre-wrap break-words rounded border border-destructive/40 bg-destructive/5 p-2 text-xs text-destructive"
      >{{ error }}</p>
      <div v-else-if="machines === null" data-testid="api-addresses-loading" class="flex items-center text-muted-foreground">
        <Loader2 class="h-4 w-4 animate-spin" aria-label="Loading" />
      </div>
      <template v-else>
        <p v-if="machines.length === 0" class="text-xs text-muted-foreground">
          No control plane machine has registered yet.
        </p>
        <section
          v-for="machine in machines"
          :key="machine.control_plane_node_id"
          class="space-y-3 rounded-lg border p-3"
          :data-testid="`api-addresses-${machine.control_plane_node_id}`"
        >
          <h3 class="text-sm font-medium">{{ machine.hostname }}</h3>
          <dl class="grid grid-cols-[auto_1fr] items-start gap-x-4 gap-y-2 text-xs">
            <dt class="py-1 text-muted-foreground">API address</dt>
            <dd class="py-0.5" data-testid="api-address">
              <ApiUrlList
                :urls="machine.api_url === null ? [] : [machine.api_url]"
                label="API address"
                :absent-reason="NO_API_ADDRESS_REASON"
              />
            </dd>
            <dt class="py-1 text-muted-foreground">LAN addresses</dt>
            <dd class="py-0.5" data-testid="lan-addresses">
              <ApiUrlList
                :urls="machine.lan_api_urls"
                label="LAN address"
                :absent-reason="machine.lan_api_urls_unavailable_reason"
              />
            </dd>
            <dt class="py-1 text-muted-foreground">{{ PLAIN_HTTP_ADDRESSES_LABEL }}</dt>
            <dd class="py-0.5" data-testid="plain-http-addresses">
              <ApiUrlList
                :urls="machine.plain_http_api_urls"
                label="Plain HTTP address"
                :absent-reason="NO_PLAIN_HTTP_REASON"
              />
            </dd>
          </dl>
        </section>
        <p class="text-xs text-muted-foreground">
          The LAN addresses are detected on the machine. The API address is the name or
          IP address you want API clients to use.
        </p>
      </template>
      <ConfigFileChangeHint
        settings="API_ADDRESS, API_HTTPS_PORT, API_TLS_MODE or API_HTTP_PORT"
        test-id="api-addresses-change-command"
      />
    </CardContent>
  </Card>
</template>

<script setup lang="ts">
/**
 * The Configuration page's "API addresses" card: every control-plane machine's URLs for
 * API clients, as the control plane sends them. They are settings of the machine, in
 * its config file, so the card shows them and names the file.
 */
import { onMounted } from 'vue'
import { Globe, Loader2 } from 'lucide-vue-next'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import ApiUrlList from '@/components/ApiUrlList.vue'
import ConfigFileChangeHint from '@/components/ConfigFileChangeHint.vue'
import {
  NO_API_ADDRESS_REASON,
  NO_PLAIN_HTTP_REASON,
  PLAIN_HTTP_ADDRESSES_LABEL,
  useApiGatewayEndpoints,
} from '@/composables/useApiGatewayEndpoints'

const { machines, error, refresh } = useApiGatewayEndpoints()

onMounted(() => {
  void refresh()
})
</script>
