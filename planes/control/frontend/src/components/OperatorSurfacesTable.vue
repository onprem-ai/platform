<template>
  <div class="flex flex-col gap-4" data-testid="operator-surfaces">
    <!-- The addresses to send the operations to, on the address this browser uses,
         each with its copy button; the key sentence below them. A spinner until the
         control plane answers. -->
    <div class="max-w-[80ch] text-sm" data-testid="operator-surface-endpoints">
      <div class="surface grid grid-cols-[auto_1fr] items-center gap-x-3 gap-y-2 p-4">
        <template v-for="endpoint in ENDPOINTS" :key="endpoint.field">
          <span class="text-muted-foreground">{{ endpoint.label }}:</span>
          <span class="flex min-w-0 items-center gap-2">
            <Loader2
              v-if="operatorSurfaceList === null && operatorSurfacesError === null"
              class="h-3.5 w-3.5 animate-spin text-muted-foreground"
              :data-testid="`operator-surface-endpoint-loading-${endpoint.field}`"
            />
            <template v-else>
              <code
                class="value-pill select-text truncate"
                :data-testid="`operator-surface-endpoint-${endpoint.field}`"
              >{{ endpointUrl(endpoint.field) ?? 'N/A' }}</code>
              <CopyButton
                :value="endpointUrl(endpoint.field) ?? ''"
                :label="endpoint.copyLabel"
                :disabled="endpointUrl(endpoint.field) === null"
                :disabled-reason="ENDPOINT_UNAVAILABLE_REASON"
              />
            </template>
          </span>
        </template>
      </div>
      <p class="mt-3 text-muted-foreground" data-testid="operator-surface-authentication">
        Send a control plane API key as a bearer token
        (<code class="font-mono text-xs">Authorization: Bearer &lt;key&gt;</code>). Create one under
        <RouterLink
          :to="{ name: RouteNames.McpAccess }"
          class="text-foreground underline underline-offset-2"
          data-testid="operator-surface-create-key-link"
        >Settings → MCP access</RouterLink>.
      </p>
    </div>

    <ApiFailureMessage
      v-if="operatorSurfacesError !== null"
      :failure="operatorSurfacesError"
      data-testid="operator-surfaces-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />
    <!-- A table on the page by itself: the card look (style.css `.surface`). -->
    <div class="surface overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead class="w-6" />
            <!-- A set width, not a maximum: the table shares its width out among its
                 columns, and a maximum on a column the table already keeps narrower
                 changes nothing. The summary wraps inside it. -->
            <TableHead class="w-[560px] min-w-[560px]">Operation</TableHead>
            <TableHead class="w-28">Effect</TableHead>
            <TableHead
              v-for="surface in OPERATOR_SURFACE_COLUMNS"
              :key="surface.field"
              class="w-16 text-center"
            >{{ surface.label }}</TableHead>
            <TableHead>MCP tool</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <TableRow v-if="operatorSurfaceList === null">
            <TableCell :colspan="OPERATOR_SURFACE_TABLE_COLUMNS">
              <Loader2
                v-if="operatorSurfacesError === null"
                class="h-4 w-4 animate-spin text-muted-foreground"
                data-testid="operator-surfaces-loading"
              />
            </TableCell>
          </TableRow>
          <template v-for="operatorSurfaceGroup in operatorSurfaceList.groups" v-else :key="operatorSurfaceGroup.group">
            <TableRow class="bg-muted/60 hover:bg-muted/60">
              <TableCell
                :colspan="OPERATOR_SURFACE_TABLE_COLUMNS"
                class="py-1.5 text-xs font-semibold uppercase tracking-wide text-muted-foreground"
                :data-testid="`operator-surface-group-${operatorSurfaceGroup.group}`"
              >{{ operatorSurfaceGroup.title }}</TableCell>
            </TableRow>
            <template
              v-for="operatorSurfaceArea in operatorSurfaceGroup.areas"
              :key="`${operatorSurfaceGroup.group}-${operatorSurfaceArea.area ?? 'none'}`"
            >
            <TableRow v-if="operatorSurfaceArea.title !== null" class="hover:bg-transparent">
              <TableCell
                :colspan="OPERATOR_SURFACE_TABLE_COLUMNS"
                class="pb-1 pt-3 text-xs font-semibold"
                :data-testid="`operator-surface-area-${operatorSurfaceArea.area ?? 'none'}`"
              >{{ operatorSurfaceArea.title }}</TableCell>
            </TableRow>
            <template
              v-for="operatorSurface in operatorSurfaceArea.operations"
              :key="`${operatorSurface.group}-${operatorSurface.operation}`"
            >
              <TableRow
                :data-testid="`operator-surface-${operatorSurface.operation}`"
                :class="operatorSurface.mcp_operation !== null ? 'cursor-pointer' : ''"
                @click="toggleOperatorSurface(operatorSurface)"
              >
                <TableCell class="w-6 py-1.5 pr-0">
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    class="size-5"
                    :data-testid="`operator-surface-toggle-${operatorSurface.operation}`"
                    :disabled="operatorSurface.mcp_operation === null"
                    :title="
                      operatorSurface.mcp_operation === null
                        ? 'This operation is not offered over MCP, so there is no agent description to show'
                        : expandedOperatorSurfaces.has(operatorSurfaceKey(operatorSurface))
                          ? 'Hide what an agent reads'
                          : 'Show what an agent reads'
                    "
                    @click.stop="toggleOperatorSurface(operatorSurface)"
                  >
                    <ChevronDown
                      v-if="expandedOperatorSurfaces.has(operatorSurfaceKey(operatorSurface))"
                      class="h-3.5 w-3.5"
                    />
                    <ChevronRight v-else class="h-3.5 w-3.5" />
                  </Button>
                </TableCell>
                <!-- The operation on its first line, its summary below it, wrapped at the
                     column's width so a long summary never widens the table. -->
                <TableCell class="whitespace-normal py-1.5">
                  <div>
                    <code class="block break-all font-mono text-xs">{{ operatorSurface.operation }}</code>
                    <span
                      v-if="operatorSurface.summary !== null"
                      class="block text-xs text-muted-foreground"
                      :data-testid="`operator-surface-summary-${operatorSurface.operation}`"
                    >{{ operatorSurface.summary }}</span>
                  </div>
                </TableCell>
                <TableCell class="py-1.5 text-xs" :data-testid="`operator-surface-effect-${operatorSurface.operation}`">
                  <span
                    v-if="operatorSurface.effect !== null"
                    class="whitespace-nowrap rounded px-1.5 py-0.5 text-[10px] font-medium"
                    :class="EFFECT_BADGE_CLASSES[operatorSurface.effect]"
                    :title="operatorSurface.effect_explanation"
                  >{{ operatorSurface.effect_label }}</span>
                  <span
                    v-else
                    class="text-muted-foreground"
                    :title="operatorSurface.effect_explanation"
                  >N/A</span>
                </TableCell>
                <TableCell
                  v-for="surface in OPERATOR_SURFACE_COLUMNS"
                  :key="surface.field"
                  class="py-1.5 text-center"
                  :title="`${surface.label}: ${operatorSurface[surface.field] ? 'yes' : 'no'}`"
                >
                  <Check v-if="operatorSurface[surface.field]" class="inline h-4 w-4 text-emerald-600" />
                  <X v-else class="inline h-4 w-4 text-muted-foreground/60" />
                </TableCell>
                <TableCell class="py-1.5 text-xs" :data-testid="`operator-surface-mcp-tool-${operatorSurface.operation}`">
                  <template v-if="operatorSurface.mcp_operation !== null">
                    <code class="font-mono">{{ operatorSurface.mcp_operation.tool }}</code>
                    <span class="text-muted-foreground"> · </span>
                    <code class="font-mono">{{ operatorSurface.mcp_operation.operation }}</code>
                  </template>
                  <span v-else class="text-muted-foreground">N/A</span>
                </TableCell>
              </TableRow>
              <TableRow
                v-if="operatorSurface.mcp_operation !== null && expandedOperatorSurfaces.has(operatorSurfaceKey(operatorSurface))"
                class="bg-muted/20 hover:bg-muted/20"
                :data-testid="`operator-surface-detail-${operatorSurface.operation}`"
              >
                <TableCell />
                <TableCell :colspan="OPERATOR_SURFACE_TABLE_COLUMNS - 1" class="py-3">
                  <div class="flex flex-col gap-3 text-xs">
                    <div class="text-muted-foreground">
                      Flat view tool: <code class="font-mono text-foreground">{{ operatorSurface.mcp_operation.flat_tool }}</code>
                    </div>
                    <p class="select-text whitespace-pre-wrap text-sm">{{ operatorSurface.mcp_operation.description }}</p>
                    <table class="w-full text-left text-xs">
                      <thead class="text-muted-foreground">
                        <tr>
                          <th class="py-1 pr-3 font-medium">Argument</th>
                          <th class="py-1 pr-3 font-medium">Type</th>
                          <th class="py-1 pr-3 font-medium">Required</th>
                          <th class="py-1 font-medium">Description</th>
                        </tr>
                      </thead>
                      <tbody>
                        <tr v-if="operatorSurface.mcp_operation.arguments.length === 0">
                          <td colspan="4" class="py-1 text-muted-foreground">No arguments.</td>
                        </tr>
                        <tr
                          v-for="argument in operatorSurface.mcp_operation.arguments"
                          :key="argument.name"
                          class="border-t align-top"
                        >
                          <td class="py-1 pr-3"><code class="font-mono">{{ argument.name }}</code></td>
                          <td class="py-1 pr-3 font-mono text-muted-foreground">{{ argument.type }}</td>
                          <td class="py-1 pr-3">{{ argument.required ? 'yes' : 'no' }}</td>
                          <td class="select-text py-1">{{ argument.description ?? 'N/A' }}</td>
                        </tr>
                      </tbody>
                    </table>
                  </div>
                </TableCell>
              </TableRow>
            </template>
            </template>
          </template>
        </TableBody>
      </Table>
    </div>
  </div>
</template>

<script setup lang="ts">
/**
 * Every operation of the control plane, what running it does, and which surfaces
 * reach it -- the admin UI, the HTTP API (OpenAPI), the MCP endpoint, the command
 * line. HTTP operations come grouped by their MCP area, and opening one shows what
 * an agent reads about it. The control plane computes every cell
 * (`/api/v1/operator-surfaces/list`), and the addresses to send the operations to;
 * this component draws them. The Documentation page shows it as the live view of
 * its API Reference page.
 */
import { onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { Check, ChevronDown, ChevronRight, Loader2, X } from 'lucide-vue-next'
import CopyButton from '@/components/CopyButton.vue'
import { RouteNames } from '@/router/route-names'

import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'
import {
  listOperatorSurfaces,
  type OperatorSurfaceList,
  type OperatorSurfaceRow,
} from '@/utils/operatorSurfaceCommands'

onMounted(refreshOperatorSurfaces)

/** The surface columns, in the order the table draws them. */
const OPERATOR_SURFACE_COLUMNS = [
  { field: 'admin_ui', label: 'UI' },
  { field: 'openapi', label: 'OpenAPI' },
  { field: 'mcp', label: 'MCP' },
  { field: 'cli', label: 'CLI' },
] as const

/** The open control, the operation and effect columns, the surface columns, and
 * the MCP tool column. */
const OPERATOR_SURFACE_TABLE_COLUMNS = 4 + OPERATOR_SURFACE_COLUMNS.length

/** The colour of each effect's badge; the words come from the control plane. */
const EFFECT_BADGE_CLASSES: Record<NonNullable<OperatorSurfaceRow['effect']>, string> = {
  read_only: 'bg-muted text-muted-foreground',
  changes_state: 'bg-amber-500/10 text-amber-700 dark:text-amber-400',
  destructive: 'bg-destructive/10 text-destructive',
}

type EndpointField = 'http_api_base_url' | 'openapi_document_url' | 'mcp_endpoint_url'

/** The addresses above the table, in the order drawn. */
const ENDPOINTS: { field: EndpointField; label: string; copyLabel: string }[] = [
  { field: 'http_api_base_url', label: 'HTTP API', copyLabel: 'the HTTP API address' },
  { field: 'openapi_document_url', label: 'OpenAPI', copyLabel: 'the OpenAPI document address' },
  { field: 'mcp_endpoint_url', label: 'MCP', copyLabel: 'the MCP endpoint address' },
]

const ENDPOINT_UNAVAILABLE_REASON =
  'The control plane could not tell the address this page reached it on'

const operatorSurfaceList = ref<OperatorSurfaceList | null>(null)

function endpointUrl(field: EndpointField): string | null {
  return operatorSurfaceList.value?.[field] ?? null
}
const operatorSurfacesError = ref<ApiFailure | null>(null)
/** The operations opened to show what an agent reads about them. */
const expandedOperatorSurfaces = ref(new Set<string>())

function operatorSurfaceKey(operatorSurface: OperatorSurfaceRow): string {
  return `${operatorSurface.group}-${operatorSurface.operation}`
}

function toggleOperatorSurface(operatorSurface: OperatorSurfaceRow): void {
  if (operatorSurface.mcp_operation === null) return
  const key = operatorSurfaceKey(operatorSurface)
  const expanded = new Set(expandedOperatorSurfaces.value)
  if (expanded.has(key)) expanded.delete(key)
  else expanded.add(key)
  expandedOperatorSurfaces.value = expanded
}

async function refreshOperatorSurfaces(): Promise<void> {
  try {
    operatorSurfaceList.value = await listOperatorSurfaces()
    operatorSurfacesError.value = null
  } catch (error) {
    operatorSurfacesError.value = apiFailureOf(error, 'The operations could not be listed')
  }
}
</script>
