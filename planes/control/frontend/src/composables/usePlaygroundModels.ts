/**
 * The playground's model list, derived from what is actually serving.
 *
 * The availability judgement is not this composable's to make: the control plane
 * computes each model name's availability and its reason, `routableModelGroups`
 * groups the inventory for display, and this composable reads both, so the
 * playground's dots can never disagree with the /apis page's. The catalog join (capabilities, the passthrough API's
 * request example, display info) is this composable's own: the /apis page joins the
 * same inventory against the same catalog, but for its own columns.
 *
 * The playground type (which panel a model gets) is derived from the deploy profile's own
 * declarations rather than gateway schemas: the `passthrough_smoke_test` (the request the
 * platform's smoke test sends to the passthrough API, as the control plane renders it)
 * says the model has a custom API the playground can pre-fill, and the capabilities say
 * whether it is an embedding model (the embeddings panel, `/v1/embeddings`). A model with
 * no passthrough_smoke_test and no
 * embedding flag is a chat model -- every routable name answers `/v1/chat/completions`.
 */

import { computed, ref, type Ref } from 'vue'
import { deployProfileKey, type DeployProfileDisplay, type Capability } from '@/utils/modelCatalogDeployProfiles'
import { useDeployProfiles } from '@/stores/deployProfiles'
import { routableModelsView } from '@/utils/routableModelGroups'
import { useLiveStream } from '@/stores/liveStats'
import { useApiGatewayEndpoints } from '@/composables/useApiGatewayEndpoints'
import type { RoutingModelAvailability } from '@/stores/liveStats'

export type PlaygroundModelType =
  | 'chat'
  | 'passthrough-json'
  | 'transcription'
  | 'image-gen'
  | 'embeddings'
  // No shipped deploy profile reaches this panel: nothing in the deploy profile format
  // selects it, so derivePlaygroundType never returns it.
  | 'h3-video'
  | 'unsupported'

/**
 * One part of a smoke test's multipart/form-data form, as the control plane renders it:
 * a text field (`value`) or a file of the deploy profile (`file`, sent under `filename`
 * with `content_type`; `size_bytes` is its size, and its bytes never reach the browser).
 */
export interface PlaygroundSmokeTestMultipartPart {
  name: string
  value: string | null
  file: string | null
  filename: string | null
  content_type: string | null
  size_bytes: number | null
}

/** One endpoint the model's passthrough API declares: its method and its full API
 * gateway path, sent after the gateway's base URL. */
export interface PlaygroundPassthroughEndpoint {
  method: string
  path: string
}

/**
 * The request the platform's smoke test sends to the model's passthrough API, as the
 * control plane renders it from the deploy profile: the model's own declaration of how
 * to call it. `path` is the full API gateway path, sent after the gateway's base URL.
 * Exactly one of `body` (a JSON request) and `multipart` (a form, part by part) is set.
 */
export interface PlaygroundPassthroughSmokeTest {
  method: string
  path: string
  headers: Record<string, string>
  body: Record<string, unknown> | null
  multipart: PlaygroundSmokeTestMultipartPart[] | null
  expected_status: number
}

export interface PlaygroundModel {
  /** The routing model id: the name clients send as `model`. */
  aiModelId: string
  schemas: string[]
  displayName: string | null
  /** Where the browser loads the model's logo from; null when there is none. */
  logoUrl: string | null
  playgroundType: PlaygroundModelType
  /** The model answers the Decisions API as well as chat: the decision panel is offered. */
  decisions: boolean
  visionCapable: boolean
  toolUse: boolean
  reasoning: boolean
  contextLength: number | null
  /** The smoke test request of the passthrough API, which the playground pre-fills;
   * null when the deploy profile declares none. */
  passthroughSmokeTest: PlaygroundPassthroughSmokeTest | null
  /** Every endpoint the passthrough API declares; empty without one. */
  passthroughEndpoints: PlaygroundPassthroughEndpoint[]
  /** The control plane's availability for this name. */
  availability: RoutingModelAvailability
  /** The availability's reason, as the control plane worded it; null when SERVING. */
  availabilityReason: string | null
  catalogMatched: boolean
}

/** What the catalog deploy profile carries that the playground reads. */
interface PlaygroundCatalogEntry {
  model_catalog_id: string
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  routing_model_id: string | null
  display: Pick<DeployProfileDisplay, 'name' | 'short_description' | 'logo_url'>
  embedding: boolean
  decisions: boolean
  multimodal: boolean
  reasoning: boolean
  tool_use: boolean
  image_output: boolean
  /** What the deployment offers, as the control plane derives it. */
  capabilities: Capability[]
  context_length: number | null
  passthrough_endpoints: PlaygroundPassthroughEndpoint[]
  passthrough_smoke_test: PlaygroundPassthroughSmokeTest | null
}

function derivePlaygroundType(
  catalogEntry: PlaygroundCatalogEntry | null,
): PlaygroundModelType {
  const passthroughSmokeTest = catalogEntry?.passthrough_smoke_test ?? null
  // An image model with a passthrough API gets the image panel, also when its API
  // declares several endpoints and so has no smoke test request: the panel sends to the
  // declared endpoints.
  if (
    catalogEntry !== null &&
    catalogEntry.passthrough_endpoints.length > 0 &&
    catalogEntry.capabilities.includes('image-gen')
  ) {
    return 'image-gen'
  }
  // A model with a declared custom API gets that model's panel: the passthrough smoke
  // test request is the model's own statement of how it is called.
  if (passthroughSmokeTest !== null) {
    if (catalogEntry !== null && catalogEntry.capabilities.includes('transcription')) {
      return 'transcription'
    }
    if (catalogEntry !== null && catalogEntry.capabilities.includes('image-gen')) {
      return 'image-gen'
    }
    return 'passthrough-json'
  }
  // No custom API: an embedding model answers /v1/embeddings, which the embeddings
  // panel exercises; every other routable name answers /v1/chat/completions.
  if (catalogEntry?.embedding) return 'embeddings'
  return 'chat'
}

function buildPlaygroundModel(
  routingModelId: string,
  availability: RoutingModelAvailability,
  availabilityReason: string | null,
  catalogEntry: PlaygroundCatalogEntry | null,
): PlaygroundModel {
  return {
    aiModelId: routingModelId,
    // Every routable name is OpenAI-compatible; the chat panel reads this.
    schemas: ['openai'],
    displayName: catalogEntry?.display.name ?? null,
    logoUrl: catalogEntry?.display.logo_url ?? null,
    playgroundType: derivePlaygroundType(catalogEntry),
    decisions: catalogEntry?.decisions ?? false,
    visionCapable: catalogEntry?.multimodal ?? false,
    toolUse: catalogEntry?.tool_use ?? false,
    reasoning: catalogEntry?.reasoning ?? false,
    contextLength: catalogEntry?.context_length ?? null,
    passthroughSmokeTest: catalogEntry?.passthrough_smoke_test ?? null,
    passthroughEndpoints: catalogEntry?.passthrough_endpoints ?? [],
    availability,
    availabilityReason,
    catalogMatched: catalogEntry !== null,
  }
}

export function usePlaygroundModels() {
  // The deploy profiles come from the one shared list (stores/deployProfiles.ts), read
  // once per sign-in and kept current by its store.
  const deployProfiles = useDeployProfiles()
  const catalogEntries = computed<PlaygroundCatalogEntry[]>(() => deployProfiles.rows ?? [])
  /** No answer yet: the rail shows its spinner. */
  const loading = computed(() => deployProfiles.loading)
  /** Catalog read failure -- the rail must show this, never an empty list. */
  const modelListError = computed<string | null>(() => {
    const failure = deployProfiles.failure
    if (failure === null) return null
    return failure.errorReportId === null
      ? failure.message
      : `${failure.message} (error report ${failure.errorReportId})`
  })
  /** Endpoint config failure -- code snippets fall back to a placeholder base URL. */
  const endpointError: Ref<string | null> = ref(null)

  // The endpoints view every page shares: the LAN URL is the manual statement or
  // the verified detection, never a guess, and one fetch serves the whole app.
  const {
    lanBaseUrl: gatewayLanBaseUrl,
    publicBaseUrl: gatewayPublicBaseUrl,
    lanBaseUrlMode: gatewayLanBaseUrlMode,
    lanUrlDetection: gatewayLanUrlDetection,
    error: gatewayEndpointsError,
    refresh: refreshGatewayEndpoints,
  } = useApiGatewayEndpoints()

  // The live inventory, grouped by the one view every surface shares: the /apis page
  // reads the same view, so a name's availability cannot differ between the pages.
  const liveStats = useLiveStream('inference_service_inventory')

  /** The control plane's availability per model name. */
  const servingModels = computed(() => {
    const byName = new Map<
      string,
      {
        availability: RoutingModelAvailability
        availabilityReason: string | null
        deployProfiles: { modelCatalogId: string; deployProfilePath: string }[]
      }
    >()
    for (const group of routableModelsView(liveStats.inferenceServiceInventory).modelGroups) {
      byName.set(group.routingModelId, {
        availability: group.availability,
        availabilityReason: group.availabilityReason,
        deployProfiles: group.deployProfiles,
      })
    }
    return byName
  })

  const playgroundModels = computed<PlaygroundModel[]>(() => {
    const catalogById = new Map(
      catalogEntries.value.map((entry) => [deployProfileKey(entry.model_catalog_id, entry.deploy_profile_path), entry]),
    )
    const models: PlaygroundModel[] = []
    for (const [routingModelId, state] of servingModels.value) {
      // The first catalog entry among this name's deploy profiles wins; several
      // profiles (quant variants) may serve one name and they declare the same API.
      let catalogEntry: PlaygroundCatalogEntry | null = null
      for (const profile of state.deployProfiles) {
        const candidate = catalogById.get(deployProfileKey(profile.modelCatalogId, profile.deployProfilePath))
        if (candidate !== undefined) {
          catalogEntry = candidate
          break
        }
      }
      // A name with no catalog match still appears: it is serving, and the chat
      // panel can exercise it even without capability flags.
      models.push(
        buildPlaygroundModel(
          routingModelId,
          state.availability,
          state.availabilityReason,
          catalogEntry,
        ),
      )
    }
    return models.sort((left, right) => left.aiModelId.localeCompare(right.aiModelId))
  })

  async function fetchEndpoints(): Promise<void> {
    endpointError.value = null
    await refreshGatewayEndpoints()
    endpointError.value = gatewayEndpointsError.value
  }

  /** Read the shared deploy profile list and the endpoints again, side by side. */
  async function refresh(): Promise<void> {
    await Promise.all([deployProfiles.refresh(), fetchEndpoints()])
  }

  return {
    playgroundModels,
    gatewayLanBaseUrl,
    gatewayPublicBaseUrl,
    gatewayLanBaseUrlMode,
    gatewayLanUrlDetection,
    loading,
    modelListError,
    endpointError,
    refresh,
  }
}
