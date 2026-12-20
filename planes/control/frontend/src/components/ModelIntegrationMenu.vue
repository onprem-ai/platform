<template>
  <DropdownMenu @update:open="onMenuOpenChange">
    <DropdownMenuTrigger as-child>
      <Button
        variant="ghost"
        size="icon"
        class="h-6 w-6 flex-shrink-0 text-muted-foreground hover:text-foreground transition-colors"
        title="Model actions"
      >
        <EllipsisVertical class="h-4 w-4" />
      </Button>
    </DropdownMenuTrigger>
    <DropdownMenuContent align="end" class="min-w-[220px]">
      <!-- Try -->
      <template v-if="canUseModelId">
        <DropdownMenuItem @click="openInPlayground">
          <FlaskConical class="h-4 w-4" />
          Open in Playground
        </DropdownMenuItem>
        <DropdownMenuItem @click="viewUsage">
          <BarChart3 class="h-4 w-4" />
          View usage
        </DropdownMenuItem>
        <DropdownMenuSeparator />
      </template>

      <!-- Integrate (always non-empty: the endpoint URL needs no page context) -->
      <DropdownMenuItem v-if="canUseModelId" @click="openCodeExamples">
        <Code class="h-4 w-4" />
        Copy code examples
      </DropdownMenuItem>
      <DropdownMenuItem v-if="canUseModelId" @click="copyModelId">
        <Copy class="h-4 w-4" />
        Copy model id
      </DropdownMenuItem>
      <DropdownMenuItem @click="copyEndpointUrl">
        <Globe class="h-4 w-4" />
        Copy endpoint URL
      </DropdownMenuItem>
      <DropdownMenuItem v-if="apiDocsSlug" @click="openApiDocs">
        <BookOpen class="h-4 w-4" />
        API docs
      </DropdownMenuItem>

      <!-- Where its lifecycle lives -->
      <template v-if="canOpenCatalogEntry || canUseModelId">
        <DropdownMenuSeparator />
        <DropdownMenuItem v-if="canOpenCatalogEntry" @click="openCatalogEntry">
          <Repeat class="h-4 w-4" />
          Open in the model catalog
        </DropdownMenuItem>
        <DropdownMenuItem v-if="canUseModelId && featureEnabled('devops_agent')" @click="investigateWithAgent">
          <Bot class="h-4 w-4" />
          Investigate with Agent
        </DropdownMenuItem>
      </template>

      <!-- Undeploy: the one lifecycle action that belongs here, because this
           is the page where a dead machine's deployment is visible. Removing
           the desired deployment is pure control-plane state; the node is
           contacted best-effort, so it works exactly when the node is gone. -->
      <template v-if="canUndeploy">
        <DropdownMenuSeparator />
        <DropdownMenuItem
          class="text-destructive focus:text-destructive"
          data-testid="undeploy-model-item"
          @click="askUndeploy"
        >
          <PackageX class="h-4 w-4" />
          Undeploy
        </DropdownMenuItem>
      </template>
    </DropdownMenuContent>
  </DropdownMenu>

  <!-- Owned by the menu so every hosting page gets it for free -->
  <Dialog v-model:open="undeployDialogOpen">
    <DialogContent class="max-w-md">
      <DialogHeader>
        <DialogTitle>Undeploy {{ context.aiModelId }}</DialogTitle>
        <DialogDescription v-if="undeployNodeIsLost">
          This machine is gone. Removing the deployment record from the control plane:
          the model disappears from this page immediately, and its record on the
          machine (if it ever returns) is superseded.
        </DialogDescription>
        <DialogDescription v-else>
          The inference node stops the model and frees its GPUs. Downloaded model
          weights are kept. The model disappears from this page once the node confirms.
        </DialogDescription>
        <DialogDescription>
          {{ undeployServiceCountLabel }} made from this deploy profile are removed.
        </DialogDescription>
      </DialogHeader>
      <div class="flex justify-end gap-2">
        <Button variant="outline" size="sm" @click="undeployDialogOpen = false">
          Cancel
        </Button>
        <Button
          variant="destructive"
          size="sm"
          data-testid="undeploy-model-confirm"
          :disabled="undeployBusy"
          @click="confirmUndeploy"
        >
          Undeploy
        </Button>
      </div>
    </DialogContent>
  </Dialog>

  <!-- Owned by the menu so every hosting page gets it for free -->
  <CurlExamplesDialog ref="curlDialogRef" />
</template>

<script setup lang="ts">
/**
 * Per-model integration menu for gateway-route listings.
 *
 * Everything here is about reaching a model that is already serving: try it, copy the
 * code to call it, find its documentation, open the catalog entry it came from. The
 * replica lifecycle actions -- restart, retry -- live on the inference node's server
 * card, next to the inventory that reports them. Undeploy lives in both places: on
 * the server card, and here, because this is the page where a dead machine's
 * deployment stays visible -- removing the desired deployment is pure control-plane
 * state, so it works exactly in the case the node cannot answer. The pod-era actions
 * that used to sit here (Details, Pod logs, Restart pods) called control-plane
 * endpoints that no longer exist and stay gone.
 */
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useControlPlaneFacts } from '@/composables/useControlPlaneFacts'
import { toast } from 'vue-sonner'
import {
  BarChart3, BookOpen, Bot, Code, Copy, EllipsisVertical, FlaskConical, Globe, PackageX, Repeat,
} from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import {
  Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle,
} from '@/components/ui/dialog'
import CurlExamplesDialog from '@/components/CurlExamplesDialog.vue'
import { RouteNames } from '@/router/route-names'
import { documentationPageLocation } from '@/composables/useDocumentation'
import { copyToClipboard } from '@/utils/clipboard'
import { useApiGatewayEndpoints } from '@/composables/useApiGatewayEndpoints'
import { undeployInferenceService } from '@/utils/inferenceServiceCommands'
import { showFailureToast } from '@/utils/error'
import type { ModelIntegrationContext } from '@/types'

const props = defineProps<{ context: ModelIntegrationContext }>()

const router = useRouter()
/** The DevOps Agent is a development checkout feature (feature flag devops_agent). */
const { featureEnabled } = useControlPlaneFacts()

const canUseModelId = computed(() => Boolean(props.context.aiModelId))
const canOpenCatalogEntry = computed(() => Boolean(props.context.deployProfilePath))
const canUndeploy = computed(
  () => (props.context.inferenceServiceIds ?? []).length > 0 && props.context.aiModelId !== null,
)
const undeployNodeIsLost = computed(() => props.context.undeployNodeIsLost === true)
const undeployDialogOpen = ref(false)
const undeployBusy = ref(false)
const undeployServiceCountLabel = computed(() => {
  const count = props.context.inferenceServiceIds?.length ?? 0
  return count === 1 ? 'One inference service' : `${count} inference services`
})

function askUndeploy(): void {
  undeployDialogOpen.value = true
}

async function confirmUndeploy(): Promise<void> {
  const serviceIds = props.context.inferenceServiceIds ?? []
  undeployBusy.value = true
  try {
    for (const inferenceServiceId of serviceIds) {
      await undeployInferenceService(inferenceServiceId)
    }
    undeployDialogOpen.value = false
    toast.success(`Undeployed ${props.context.aiModelId}`)
  } catch (error: unknown) {
    showFailureToast(`Undeploy failed for ${props.context.aiModelId}`, error, 'The control plane did not accept the undeploy request')
  } finally {
    undeployBusy.value = false
  }
}

// The documentation page of the model's inference API ('<group>/<file>', see
// documentationPageLocation).
const apiDocsSlug = computed<string | null>(() => {
  const schemas = props.context.schemas ?? []
  if (schemas.includes('openai')) return 'guides/inference-api/chat-completions'
  if (schemas.includes('anthropic')) return 'guides/inference-api/messages-anthropic'
  if (schemas.length > 0) return null
  // No schema claim: a routable model name still answers the OpenAI-compatible path,
  // which is the most common thing an operator wants the docs for.
  return 'guides/inference-api/chat-completions'
})

// The endpoints view every page shares. The menu prefetches it on open so item
// clicks resolve instantly; a failure surfaces as an error toast when (and
// only when) an item that needs the data is clicked.
const {
  lanBaseUrl: gatewayLanBaseUrl,
  publicBaseUrl: gatewayPublicBaseUrl,
  lanBaseUrlMode: gatewayLanBaseUrlMode,
  lanUrlDetection: gatewayLanUrlDetection,
  error: gatewayEndpointsError,
  refresh: refreshGatewayUrls,
} = useApiGatewayEndpoints()

function onMenuOpenChange(open: boolean): void {
  if (!open) return
  void refreshGatewayUrls()
}

function resolveGatewayBaseUrl(): string | null {
  return gatewayPublicBaseUrl.value ?? gatewayLanBaseUrl.value ?? null
}

function openInPlayground(): void {
  void router.push({ name: RouteNames.Playground, query: { model: props.context.aiModelId } })
}

function viewUsage(): void {
  void router.push({ name: RouteNames.Apis, query: { model: props.context.aiModelId } })
}

const curlDialogRef = ref<InstanceType<typeof CurlExamplesDialog> | null>(null)

async function openCodeExamples(): Promise<void> {
  if (!props.context.aiModelId) return
  await refreshGatewayUrls()
  if (gatewayEndpointsError.value) {
    toast.error('Failed to load endpoint config', {
      description: gatewayEndpointsError.value,
    })
    return
  }
  const baseUrl = resolveGatewayBaseUrl()
  curlDialogRef.value?.openDialog(props.context.aiModelId, baseUrl ?? 'https://<GATEWAY_IP>')
}

function copyModelId(): void {
  void copyToClipboard(props.context.aiModelId ?? '', 'Model id copied')
}

async function copyEndpointUrl(): Promise<void> {
  await refreshGatewayUrls()
  if (gatewayEndpointsError.value) {
    toast.error('Failed to load endpoint config', {
      description: gatewayEndpointsError.value,
    })
    return
  }
  const endpointUrl = resolveGatewayBaseUrl()
  if (!endpointUrl) {
    // Detection that could not verify a URL carries its own actionable reason;
    // everything else is genuinely unconfigured.
    const detectionUnavailable =
      gatewayLanBaseUrlMode.value === 'automatic'
      && gatewayLanUrlDetection.value?.status === 'unavailable'
    toast.error(
      detectionUnavailable
        ? 'No API gateway endpoint is available'
        : 'No gateway endpoint configured',
      {
        description:
          detectionUnavailable
            && gatewayLanUrlDetection.value?.status === 'unavailable'
            ? gatewayLanUrlDetection.value.reason
            : "Configure the API gateway's LAN or public URL on the Configuration page.",
      },
    )
    return
  }
  void copyToClipboard(endpointUrl, 'Endpoint URL copied')
}

function openApiDocs(): void {
  if (!apiDocsSlug.value) return
  void router.push(documentationPageLocation(apiDocsSlug.value))
}

function openCatalogEntry(): void {
  // The Models page consumes ?search= into its search box; the deploy profile path is
  // matched by the existing id filter, so the page opens on that card.
  void router.push({ name: RouteNames.Models, query: { search: props.context.deployProfilePath } })
}

function investigateWithAgent(): void {
  const prompt =
    `Investigate the deployed model "${props.context.aiModelId}". Check its inference`
    + ' service replica on the inference node it runs on (phase, container restarts,'
    + ' recent errors) and report anything unhealthy or misconfigured, with suggested'
    + ' remediation.'
  void router.push({ name: RouteNames.DevopsAgent, query: { investigatePrompt: prompt } })
}
</script>
