/**
 * The one definition of what the model catalog source APIs send and expect.
 *
 * The Configuration → Catalogs is the only caller of the management commands, and every
 * signed-in page may read the list; the backend splits those the same way
 * (model-catalog:read for `catalogs/list`, model-catalog:write for add, remove,
 * check-updates and fetch-updates).
 *
 * The list envelope key is pinned here for the same reason
 * `modelCatalogDeployProfiles.ts` pins its own: a response that is 200 without the
 * expected key is an exception, never an empty list, so an empty catalogs page is
 * always a really empty registry and never a silently renamed key.
 */

import axios from 'axios'

export const MODEL_CATALOGS_LIST_PATH = '/api/v1/model-catalog/catalogs/list'
export const MODEL_CATALOGS_ADD_PATH = '/api/v1/model-catalog/catalogs/add'
export const MODEL_CATALOGS_REMOVE_PATH = '/api/v1/model-catalog/catalogs/remove'
export const MODEL_CATALOG_FETCH_UPDATES_PATH =
  '/api/v1/model-catalog/catalogs/fetch-updates'
export const MODEL_CATALOG_CHECK_UPDATES_PATH =
  '/api/v1/model-catalog/catalogs/check-updates'

/** One registered model catalog, as the list endpoint and the live channel send it. */
export interface ModelCatalogView {
  /** A UUID the control plane generated when the catalog was added. */
  model_catalog_id: string
  /** The optional short name; null when the catalog has none. */
  name: string | null
  /** Set on a draft: the catalog it drafts for. A draft is listed right after its
   * catalog; its git_ref is its branch (drafts/<name>). Null on a catalog. */
  draft_of_model_catalog_id: string | null
  /** The https:// address of the upstream repository the catalog follows; null for a
   * catalog without an upstream, changed by git push to the control plane. */
  source_location: string | null
  git_ref: string
  /** The directory inside a git catalog's repository that is the catalog's root; null
   * for the whole repository and for every other source. */
  git_subdirectory: string | null
  enabled: boolean
  /** An official OnPrem AI catalog: its repository is under github.com/onprem-ai/ or on
   * onprem.ai, decided by the control plane from the address alone. */
  is_official: boolean
  credential_configured: boolean
  retained_revisions: number
  current_model_catalog_revision_id: string | null
  deploy_profile_count: number
  invalid_deploy_profile_count: number
  last_fetch_started_at: string | null
  last_fetch_finished_at: string | null
  last_fetch_status: 'ok' | 'failed' | null
  last_fetch_reason: string | null
  /** The newest revision the catalog's source offers, as of `available_checked_at`;
   * equal to the current revision when there is nothing to apply. */
  available_model_catalog_revision_id: string | null
  available_checked_at: string | null
  /** Whether the source offers a newer revision than the current one, decided by the
   * control plane. */
  update_available: boolean
  last_check_status: 'ok' | 'failed' | null
  last_check_reason: string | null
  /** When the running import started; null when none runs. */
  import_started_at: string | null
}

/** Add a catalog: a git repository the control plane follows (the control plane's
 * `ModelCatalogAddRequest`). The control plane gives it an id. */
export interface ModelCatalogAddRequest {
  name?: string
  /** The upstream repository; left out for a catalog without an upstream. */
  source_location?: string
  git_ref: string
  git_subdirectory?: string
  retained_revisions?: number
  enabled?: boolean
}

export const MODEL_CATALOGS_UPDATE_PATH = '/api/v1/model-catalog/catalogs/update'

/** Change a catalog's settings (the control plane's `ModelCatalogUpdateRequest`):
 * every field left out keeps its value. */
export interface ModelCatalogUpdateRequest {
  model_catalog_id: string
  name?: string
  remove_name?: boolean
  source_location?: string
  remove_upstream?: boolean
  git_subdirectory?: string
  whole_repository?: boolean
  git_ref?: string
  retained_revisions?: number
  enabled?: boolean
}

/** Change one catalog's settings; answers the catalog as it is now. */
export async function updateModelCatalog(request: ModelCatalogUpdateRequest): Promise<ModelCatalogView> {
  const response = await axios.post<Partial<Record<'model_catalog', unknown>>>(MODEL_CATALOGS_UPDATE_PATH, request)
  const catalog = response.data?.model_catalog
  if (typeof catalog !== 'object' || catalog === null) {
    throw new Error(
      `${MODEL_CATALOGS_UPDATE_PATH} returned no \`model_catalog\` object (body keys: ` +
        `${describeKeys(response.data)}), so the catalog's settings are unknown`,
    )
  }
  return catalog as ModelCatalogView
}

/** How a catalog is named to people: its name, or the start of its id without one. */
export function catalogLabel(catalog: Pick<ModelCatalogView, 'name' | 'model_catalog_id'>): string {
  return catalog.name ?? catalog.model_catalog_id.slice(0, 8)
}

/** A draft's own name: its branch without the drafts/ prefix. */
export function draftName(draft: Pick<ModelCatalogView, 'git_ref'>): string {
  return draft.git_ref.replace(/^drafts\//, '')
}

/** How a catalog or a draft is named on screen: a draft as "<catalog> / <draft>". */
export function catalogOrDraftLabel(
  catalog: Pick<ModelCatalogView, 'name' | 'model_catalog_id' | 'draft_of_model_catalog_id' | 'git_ref'>,
  catalogs: readonly Pick<ModelCatalogView, 'name' | 'model_catalog_id'>[],
): string {
  if (catalog.draft_of_model_catalog_id === null) return catalogLabel(catalog)
  const parent = catalogs.find((candidate) => candidate.model_catalog_id === catalog.draft_of_model_catalog_id)
  return `${parent ? catalogLabel(parent) : catalog.draft_of_model_catalog_id.slice(0, 8)} / ${draftName(catalog)}`
}

const DRAFTS_PATH = '/api/v1/model-catalog/catalogs/drafts'

export interface DraftResult {
  model_catalog: ModelCatalogView
  import_finished: boolean
  import_pending_reason: string | null
}

/** Start a draft (branch drafts/<draftName>) of a catalog without an upstream. */
export async function createDraft(modelCatalogId: string, draftNameValue: string): Promise<DraftResult> {
  const response = await axios.post<DraftResult>(`${DRAFTS_PATH}/create`, {
    model_catalog_id: modelCatalogId,
    draft_name: draftNameValue,
  })
  return response.data
}

/** Publish a draft into its catalog (a fast-forward); the draft is removed. */
export async function publishDraft(draftModelCatalogId: string): Promise<DraftResult> {
  const response = await axios.post<DraftResult>(`${DRAFTS_PATH}/publish`, { draft_model_catalog_id: draftModelCatalogId })
  return response.data
}

/** Discard a draft and its branch; the catalog is unchanged. */
export async function discardDraft(draftModelCatalogId: string): Promise<DraftResult> {
  const response = await axios.post<DraftResult>(`${DRAFTS_PATH}/discard`, { draft_model_catalog_id: draftModelCatalogId })
  return response.data
}

/** What a dry run of `catalogs/add` found in the source, without registering anything. */
export interface ModelCatalogSourceCheck {
  /** The commit the git ref points at now. */
  revision: string
  deploy_profile_count: number
  invalid_deploy_profiles: { deploy_profile_path: string; reason: string | null }[]
}

/** Read a git source the way an import does, and register nothing: the Add dialog's
 * Check source. A source that cannot be read is refused with the reason. */
export async function checkModelCatalogSource(
  request: Omit<ModelCatalogAddRequest, 'enabled' | 'retained_revisions' | 'name'> & { source_location: string },
): Promise<ModelCatalogSourceCheck> {
  const response = await axios.post<Partial<Record<'dry_run', unknown>>>(MODEL_CATALOGS_ADD_PATH, {
    ...request,
    dry_run: true,
  })
  const check = response.data?.dry_run
  if (typeof check !== 'object' || check === null) {
    throw new Error(
      `${MODEL_CATALOGS_ADD_PATH} returned no \`dry_run\` object (body keys: ` +
        `${describeKeys(response.data)}), so what the source holds is unknown`,
    )
  }
  return check as ModelCatalogSourceCheck
}

/** Every registered model catalog with its status. */
export async function fetchModelCatalogs(): Promise<ModelCatalogView[]> {
  const response = await axios.get<
    Partial<Record<'model_catalogs', unknown>>
  >(MODEL_CATALOGS_LIST_PATH)

  const catalogs = response.data?.model_catalogs
  if (!Array.isArray(catalogs)) {
    throw new Error(
      `${MODEL_CATALOGS_LIST_PATH} returned no \`model_catalogs\` array (body keys: ` +
        `${describeKeys(response.data)}), so the model catalog sources cannot be listed`,
    )
  }
  return catalogs as ModelCatalogView[]
}

/** Register one catalog and start its first import; the outcome lands on its status. */
export async function addModelCatalog(
  request: ModelCatalogAddRequest,
): Promise<ModelCatalogView> {
  const response = await axios.post<
    Partial<Record<'model_catalog', unknown>>
  >(MODEL_CATALOGS_ADD_PATH, request)

  const catalog = response.data?.model_catalog
  if (typeof catalog !== 'object' || catalog === null) {
    throw new Error(
      `${MODEL_CATALOGS_ADD_PATH} returned no \`model_catalog\` object (body keys: ` +
        `${describeKeys(response.data)}), so the catalog's registration state is unknown`,
    )
  }
  return catalog as ModelCatalogView
}

/**
 * Unregister one catalog, its index, and its content.
 *
 * Returns the remaining catalogs, so the page answers its own next list read.
 */
export async function removeModelCatalog(
  modelCatalogId: string,
): Promise<ModelCatalogView[]> {
  const response = await axios.post<
    Partial<Record<'model_catalogs', unknown>>
  >(MODEL_CATALOGS_REMOVE_PATH, { model_catalog_id: modelCatalogId })

  const catalogs = response.data?.model_catalogs
  if (!Array.isArray(catalogs)) {
    throw new Error(
      `${MODEL_CATALOGS_REMOVE_PATH} returned no \`model_catalogs\` array (body keys: ` +
        `${describeKeys(response.data)}), so the remaining model catalogs are unknown`,
    )
  }
  return catalogs as ModelCatalogView[]
}

/** Ask one catalog's source whether it offers a newer revision; imports nothing. */
export async function checkModelCatalogUpdates(
  modelCatalogId: string,
): Promise<ModelCatalogView> {
  const response = await axios.post<
    Partial<Record<'model_catalog', unknown>>
  >(MODEL_CATALOG_CHECK_UPDATES_PATH, { model_catalog_id: modelCatalogId })

  const catalog = response.data?.model_catalog
  if (typeof catalog !== 'object' || catalog === null) {
    throw new Error(
      `${MODEL_CATALOG_CHECK_UPDATES_PATH} returned no \`model_catalog\` object ` +
        `(body keys: ${describeKeys(response.data)}), so the catalog's update state is ` +
        'unknown',
    )
  }
  return catalog as ModelCatalogView
}

export const MODEL_CATALOGS_CHECK_ALL_UPDATES_PATH =
  '/api/v1/model-catalog/catalogs/check-all-updates'

/** What check-all-updates answers: every catalog's view, and which ones it asked. */
export interface ModelCatalogCheckAllUpdatesResult {
  model_catalogs: ModelCatalogView[]
  /** False while another check was already running; nothing was asked then. */
  check_ran: boolean
  checked_model_catalog_ids: string[]
  /** Every enabled catalog was checked at or after this time (ISO 8601); null when
   * one was never checked or none is enabled. */
  every_catalog_checked_at: string | null
}

/**
 * Ask the source of every enabled catalog whether it offers a newer revision; imports
 * nothing. Without `force`, the control plane skips a catalog checked within the last
 * two minutes, so a page may call this every time it opens.
 */
export async function checkAllModelCatalogUpdates(
  options: { force?: boolean } = {},
): Promise<ModelCatalogCheckAllUpdatesResult> {
  const response = await axios.post<Partial<ModelCatalogCheckAllUpdatesResult>>(
    MODEL_CATALOGS_CHECK_ALL_UPDATES_PATH,
    { force: options.force ?? false },
  )
  const catalogs = response.data?.model_catalogs
  if (!Array.isArray(catalogs)) {
    throw new Error(
      `${MODEL_CATALOGS_CHECK_ALL_UPDATES_PATH} returned no \`model_catalogs\` array ` +
        `(body keys: ${describeKeys(response.data)}), so the catalogs' update state is ` +
        'unknown',
    )
  }
  // Null is an answer (a catalog never checked); a missing or unreadable time is not,
  // and never becomes a time the page shows.
  const checkedAt = response.data?.every_catalog_checked_at
  if (checkedAt !== null && (typeof checkedAt !== 'string' || Number.isNaN(Date.parse(checkedAt)))) {
    throw new Error(
      `${MODEL_CATALOGS_CHECK_ALL_UPDATES_PATH} returned no readable ` +
        `\`every_catalog_checked_at\` (got ${JSON.stringify(checkedAt) ?? 'nothing'}; body ` +
        `keys: ${describeKeys(response.data)}), so when the catalogs were last checked is ` +
        'unknown. Reload the page; if this persists, the control plane runs an older ' +
        'version than this page',
    )
  }
  return response.data as ModelCatalogCheckAllUpdatesResult
}

/** Import one catalog's newest content, if it changed; per catalog, no bulk mode. */
export async function fetchModelCatalogUpdates(
  modelCatalogId: string,
): Promise<ModelCatalogView> {
  const response = await axios.post<
    Partial<Record<'model_catalog', unknown>>
  >(MODEL_CATALOG_FETCH_UPDATES_PATH, { model_catalog_id: modelCatalogId })

  const catalog = response.data?.model_catalog
  if (typeof catalog !== 'object' || catalog === null) {
    throw new Error(
      `${MODEL_CATALOG_FETCH_UPDATES_PATH} returned no \`model_catalog\` object ` +
        `(body keys: ${describeKeys(response.data)}), so the catalog's fetch state is ` +
        'unknown',
    )
  }
  return catalog as ModelCatalogView
}

function describeKeys(value: unknown): string {
  if (value === null || value === undefined || typeof value !== 'object') {
    return value === undefined ? 'none' : typeof value
  }

  const keys = Object.keys(value)

  return keys.length > 0 ? keys.join(', ') : 'none'
}

/** A catalog name from a repository's name and its subdirectory's last part, in the
 * name's form (lowercase letters, digits, single hyphens): the Add dialog's suggestion. */
export function suggestedCatalogName(location: string, subdirectory: string): string {
  const repository = location.trim().replace(/\/+$/, '').replace(/\.git$/, '').split('/').pop() ?? ''
  const folder = subdirectory.trim().replace(/\/+$/, '').split('/').pop() ?? ''
  return [repository, folder]
    .filter((part) => part !== '')
    .join('-')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 64)
}

export const MODEL_CATALOG_GIT_ACCESS_PATH = '/api/v1/model-catalog/catalogs/git-access'

/** How to reach one catalog with git (the control plane's `ModelCatalogGitAccess`). */
export interface ModelCatalogGitAccess {
  model_catalog_id: string
  git_clone_url: string | null
  git_branch: string | null
  git_clone_command: string | null
  git_push_command: string | null
  git_push_accepted: boolean
  git_push_refused_reason: string | null
}

export async function fetchModelCatalogGitAccess(modelCatalogId: string): Promise<ModelCatalogGitAccess> {
  const response = await axios.get<ModelCatalogGitAccess>(MODEL_CATALOG_GIT_ACCESS_PATH, {
    params: { model_catalog_id: modelCatalogId },
  })
  if (typeof response.data?.git_push_accepted !== 'boolean') {
    throw new Error(`${MODEL_CATALOG_GIT_ACCESS_PATH} returned no git access, so how to reach the catalog with git is unknown`)
  }
  return response.data
}

/** Which mark an upstream's host gets: GitHub, GitLab, or any other git server. */
export function upstreamHostKind(repositoryUrl: string | null): 'github' | 'gitlab' | 'git' {
  let host: string
  try {
    host = new URL(repositoryUrl ?? '').hostname.toLowerCase()
  } catch {
    return 'git'
  }
  if (host === 'github.com' || host.endsWith('.github.com')) return 'github'
  if (host === 'gitlab.com' || host.split('.').includes('gitlab')) return 'gitlab'
  return 'git'
}
