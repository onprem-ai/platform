/**
 * The one definition of what the model catalog deploy profile list endpoint returns.
 *
 * Four call sites -- `ModelsPage.vue`, `NodeCards.vue`, `ApisPage.vue`, and
 * `usePlaygroundModels.ts` -- each fetched this list and spelled the response envelope by hand.
 * When the control plane renamed the key from `configs` to `deploy_profiles`, all four kept
 * their HTTP 200, each fell through its own `?? []` fallback, and the model catalog rendered
 * empty with no error anywhere: not in the response body, not in the console, not in the
 * backend log. That is the failure mode this module exists to make impossible.
 *
 * So the key is written here once, and a response that is 200 without it is an exception
 * rather than an empty list. An empty catalog and a catalog this process cannot read are
 * different facts, and the operator deserves to be told which one happened. The matching
 * backend test is
 * `test_the_deploy_profile_list_envelope_names_the_key_the_frontend_reads`.
 */

import axios from 'axios'

export const MODEL_CATALOG_LIST_PATH = '/api/v1/model-catalog/deploy-profiles/list'

/** How the catalog card shows a deploy profile: the marker's own `display` block, under
 * its own keys, as every entry of the list carries it. */
export interface DeployProfileDisplay {
  name: string
  /** The line the author highlights under the name, or null. */
  subtitle: string | null
  /** The logo's path in the profile directory (display.logo), or null when the
   * profile names none or its file cannot be shown. */
  logo: string | null
  /** Where the browser loads the logo from, as the control plane gives it; null when
   * there is no logo to show. */
  logo_url: string | null
  short_description: string
  /** How far the profile is tested, not how mature the model is. Null when the profile
   * names a maturity this control plane does not know (one a later release added): the
   * control plane reads the profile without the label, and it deploys the same. */
  maturity: 'experimental' | 'validated' | 'stable' | 'deprecated' | 'unsupported' | null
  /** Who wrote this deploy profile; not the model's creator. Null only for a profile
   * indexed by an earlier release, until its catalog is imported again. */
  author: string | null
}

/** One catalog file the control plane could not read, with the complete reason it gave. */
export interface ModelCatalogLoadError {
  deploy_profile_path: string
  file: string
  error: string
}

/** One hardware product a listed deploy profile is tested on. */
export interface HardwareProductFilterOption {
  hardware_product_id: string
  /** The hardware catalog's name; null when the hardware catalog lists no such product. */
  display_name: string | null
}

/** One enabled model catalog the list can be filtered by, with what names it on screen
 * (`catalogOrDraftLabel`). */
export interface ModelCatalogFilterOption {
  model_catalog_id: string
  /** The catalog's optional short name; null when it has none. */
  name: string | null
  /** Set on a draft: the catalog it drafts for. Null on a catalog. */
  draft_of_model_catalog_id: string | null
  git_ref: string
}

/** What the list can be filtered by, and what the registered inference nodes have. The
 * list itself is never filtered by it. */
export interface DeployProfileFilterOptions {
  /** Every enabled model catalog, the official deployment catalog first. */
  model_catalogs: ModelCatalogFilterOption[]
  /** The ids of `model_catalogs` that follow the official deployment catalog
   * (github.com/onprem-ai/deployment-catalog); the Models page's default selection. */
  official_deployment_catalog_ids: string[]
  /** Every `gpu_count` a listed profile declares, ascending. */
  gpu_counts: number[]
  hardware_products: HardwareProductFilterOption[]
  /** The values of `gpu_counts` one registered inference node has enough GPUs for;
   * empty when no inference node reported its GPUs. */
  gpu_counts_that_fit_an_inference_node: number[]
  /** The ids of `hardware_products` a registered inference node has a GPU of. */
  hardware_product_ids_on_inference_nodes: string[]
}

export interface ModelCatalogDeployProfileList<DeployProfileType> {
  deployProfiles: DeployProfileType[]
  errors: ModelCatalogLoadError[]
  /** Null only when the response carried none; a page that offers these filters treats
   * that as a broken response. */
  filterOptions: DeployProfileFilterOptions | null
}

/**
 * List the deploy profiles, optionally of one model catalog only.
 *
 * `DeployProfileType` is the caller's own view of an entry: every reader here wants a
 * different subset of the summary, and the control plane is free to add fields.
 */
export async function fetchModelCatalogDeployProfiles<DeployProfileType>(
  options: { catalogId?: string } = {},
): Promise<ModelCatalogDeployProfileList<DeployProfileType>> {
  const requestConfig = options.catalogId
    ? { params: { model_catalog_id: options.catalogId } }
    : undefined
  const response = await axios.get<
    Partial<Record<'deploy_profiles' | 'errors' | 'filter_options', unknown>>
  >(MODEL_CATALOG_LIST_PATH, requestConfig)

  const deployProfiles = response.data?.deploy_profiles
  if (!Array.isArray(deployProfiles)) {
    throw new Error(
      `${MODEL_CATALOG_LIST_PATH} returned no \`deploy_profiles\` array (body keys: ${describeKeys(response.data)}), ` +
        'so the model catalog cannot be listed',
    )
  }

  return {
    deployProfiles: deployProfiles as DeployProfileType[],
    errors: (Array.isArray(response.data?.errors) ? response.data.errors : []) as ModelCatalogLoadError[],
    filterOptions: (response.data?.filter_options ?? null) as DeployProfileFilterOptions | null,
  }
}

function describeKeys(value: unknown): string {
  if (value === null || value === undefined || typeof value !== 'object') {
    return value === undefined ? 'none' : typeof value
  }

  const keys = Object.keys(value)

  return keys.length > 0 ? keys.join(', ') : 'none'
}
