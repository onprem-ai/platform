/**
 * A deploy profile's revisions: the commits of its catalog that changed its directory,
 * read from GET /api/v1/model-catalog/deploy-profiles/revisions/list, and which of them
 * the profile's inference services run.
 *
 * The control plane parses every subject, decides which revisions are applied, and says
 * on which row a deployed commit belongs. This module only names a change type for a
 * person and gathers the live inventory's replicas of the profile by service and commit.
 */
import axios from 'axios'
import type { InferenceServiceInventorySnapshot } from '@/stores/liveStats'

export const DEPLOY_PROFILE_REVISIONS_LIST_PATH = '/api/v1/model-catalog/deploy-profiles/revisions/list'

/** One commit of the catalog that changed a file of the deploy profile. Mirrors the
 * control-plane Pydantic `DeployProfileRevisionRow` field-for-field. */
export interface DeployProfileRevisionRow {
  model_catalog_revision_id: string
  committed_at: string
  subject: string
  change_type: string | null
  scope: string | null
  breaking: boolean
  text: string
  pull_request_number: number | null
  commit_url: string | null
  pull_request_url: string | null
  /** False for a commit the catalog's branch holds and the catalog has not been updated
   * to yet: it is listed, and cannot be deployed before the catalog is updated. */
  applied: boolean
}

/** One catalog commit that replicas of the profile's services run, with the row it is
 * shown on; null when the catalog's repository no longer holds the commit. */
export interface DeployedRevision {
  model_catalog_revision_id: string
  shown_on_revision_id: string | null
}

/** Mirrors the control-plane Pydantic `DeployProfileRevisionListResponse`. */
export interface DeployProfileRevisionList {
  revisions: DeployProfileRevisionRow[]
  read_at_model_catalog_revision_id: string
  catalog_current_model_catalog_revision_id: string
  /** The newest applied row: what a deploy without a revision runs. */
  current_revision_id: string | null
  /** Null when the account may not read inference services. */
  deployed_revisions: DeployedRevision[] | null
  history_url: string | null
  next_cursor: string | null
}

/** Every revision of one profile, newest first: each page is read until the last. */
export async function fetchDeployProfileRevisions(
  modelCatalogId: string,
  deployProfilePath: string,
): Promise<DeployProfileRevisionList> {
  let cursor: string | null = null
  const revisions: DeployProfileRevisionRow[] = []
  for (;;) {
    const response: { data: DeployProfileRevisionList } = await axios.get<DeployProfileRevisionList>(
      DEPLOY_PROFILE_REVISIONS_LIST_PATH,
      {
        params: {
          model_catalog_id: modelCatalogId,
          deploy_profile_path: deployProfilePath,
          limit: 200,
          ...(cursor === null ? {} : { cursor }),
        },
      },
    )
    const page = response.data
    revisions.push(...page.revisions)
    if (page.next_cursor === null) return { ...page, revisions }
    cursor = page.next_cursor
  }
}

/** The calendar date of a commit in the browser's time zone, as YYYY-MM-DD: the same
 * day the full local time shows. */
export function localDate(committedAt: string): string {
  const date = new Date(committedAt)
  const two = (value: number) => String(value).padStart(2, '0')
  return `${date.getFullYear()}-${two(date.getMonth() + 1)}-${two(date.getDate())}`
}

/** The first seven characters of a commit, as git hosting sites show it. */
export function shortRevision(modelCatalogRevisionId: string): string {
  return modelCatalogRevisionId.slice(0, 7)
}

const CHANGE_TYPE_LABELS: Record<string, string> = {
  feat: 'Feature',
  fix: 'Fix',
  perf: 'Performance',
  docs: 'Docs',
  journal: 'Journal',
  chore: 'Maintenance',
  refactor: 'Maintenance',
  style: 'Maintenance',
  build: 'Maintenance',
  ci: 'Maintenance',
}

/** A change type in a person's words; a type without a word of its own as written;
 * null for a subject without a type. */
export function changeTypeLabel(changeType: string | null): string | null {
  if (changeType === null) return null
  return CHANGE_TYPE_LABELS[changeType] ?? changeType
}

/** The replicas of one inference service that run one catalog commit. */
export interface DeployedGroup {
  inferenceServiceId: string
  /** The model name clients send; null for a service that answers only to its id. */
  routingModelId: string | null
  modelCatalogRevisionId: string
  /** The row the group is shown on; null when no row holds its commit. */
  shownOnRevisionId: string | null
  /** Whether the control plane's list named this commit: false for a deployment the
   * live inventory shows before the list was read again. */
  rowAnswered: boolean
  replicaCount: number
  /** Whether the service runs its profile with files replaced at deploy. */
  edited: boolean
  /** Why redeploy is not available for the service; null when it is. */
  redeployUnavailableReason: string | null
}

/**
 * The profile's replicas in the live inventory, by service and commit: one group per
 * pair, never one per service, so replicas of one service on two commits are two
 * groups. A replica being removed, and one deployed before revisions were recorded, is
 * in no group.
 */
export function deployedGroups(
  snapshot: InferenceServiceInventorySnapshot,
  modelCatalogId: string,
  deployProfilePath: string,
  deployedRevisions: DeployedRevision[],
): DeployedGroup[] {
  const shownOn = new Map(deployedRevisions.map((entry) => [entry.model_catalog_revision_id, entry.shown_on_revision_id]))
  const groups = new Map<string, DeployedGroup>()
  for (const node of Object.values(snapshot.inference_nodes_by_id)) {
    for (const replica of Object.values(node.inference_service_replicas_by_id)) {
      if (replica.model_catalog_id !== modelCatalogId || replica.deploy_profile_path !== deployProfilePath) continue
      if (replica.removal_requested_at !== null || replica.model_catalog_revision_id === null) continue
      const key = `${replica.inference_service_id}\u0000${replica.model_catalog_revision_id}`
      const group = groups.get(key)
      if (group !== undefined) {
        group.replicaCount += 1
        continue
      }
      groups.set(key, {
        inferenceServiceId: replica.inference_service_id,
        routingModelId: replica.routing_model_id,
        modelCatalogRevisionId: replica.model_catalog_revision_id,
        shownOnRevisionId: shownOn.get(replica.model_catalog_revision_id) ?? null,
        rowAnswered: shownOn.has(replica.model_catalog_revision_id),
        replicaCount: 1,
        edited: replica.deploy_profile_edited,
        redeployUnavailableReason: replica.redeploy_unavailable_reason,
      })
    }
  }
  return [...groups.values()].sort((left, right) =>
    (left.routingModelId ?? left.inferenceServiceId).localeCompare(right.routingModelId ?? right.inferenceServiceId)
    || left.inferenceServiceId.localeCompare(right.inferenceServiceId)
    || left.modelCatalogRevisionId.localeCompare(right.modelCatalogRevisionId),
  )
}

/** What tells the tab to read again: the pairs of service and commit the profile runs.
 * A deploy, an undeploy and a redeploy change it; a replica's progress does not. */
export function deployedGroupsKey(groups: DeployedGroup[]): string {
  return groups.map((group) => `${group.inferenceServiceId}@${group.modelCatalogRevisionId}`).join(',')
}
