/**
 * The files a deploy ran, as the control plane keeps them after the service, the deploy
 * profile or its catalog is removed (`/api/v1/inference-services/deployed-profiles`).
 */

import axios from 'axios'
import type { CodeEditorLanguage } from '@/components/CodeEditor.vue'
import type { DeployProfileFileNode } from '@/utils/deployProfileFileCommands'

export type DeployedFileChange = 'edited' | 'added' | 'removed'

/** Mirrors `CatalogProfileOfDeploy`. */
export interface CatalogProfileOfDeploy {
  model_catalog_id: string
  deploy_profile_path: string
  /** The commit it was deployed from; null when the deploy's record does not hold it. */
  model_catalog_revision_id: string | null
  /** Why the catalog cannot show the profile now; null when it can. */
  unavailable_reason: string | null
}

/** Mirrors `DeployOfTheseFiles`. */
export interface DeployOfTheseFiles {
  deployed_at: string
  inference_service_id: string
  routing_model_id: string | null
  model_catalog_id: string | null
  deploy_profile_path: string | null
  model_catalog_revision_id: string | null
  removed: boolean
}

/** Mirrors `DeployedProfileFiles`. */
export interface DeployedProfileFiles {
  deployed_profile_snapshot_digest: string
  edited_at_deploy: boolean | null
  /** Why there are no changes to show; null when the files were compared. */
  not_compared_reason: string | null
  changes: Record<string, DeployedFileChange>
  default_open_path: string
  files: DeployProfileFileNode[]
  catalog_profile: CatalogProfileOfDeploy | null
  deploys_of_these_files: DeployOfTheseFiles[]
  deploys_of_these_files_total: number
}

/** Mirrors `DeployedProfileFileContent`. */
export interface DeployedProfileFileContent {
  path: string
  language: CodeEditorLanguage
  /** The file as it ran; null for one the operator removed. */
  content: string | null
  change: DeployedFileChange | null
  diff: string | null
  not_compared_reason: string | null
}

const DEPLOYED_PROFILES = '/api/v1/inference-services/deployed-profiles'

/** `deployedProfile`: the digest, or the id of an inference service or a replica. */
export async function listDeployedProfileFiles(deployedProfile: string): Promise<DeployedProfileFiles> {
  const response = await axios.post<DeployedProfileFiles>(`${DEPLOYED_PROFILES}/list-files`, {
    deployed_profile: deployedProfile,
  })
  return response.data
}

export async function readDeployedProfileFile(deployedProfile: string, path: string): Promise<DeployedProfileFileContent> {
  const response = await axios.post<DeployedProfileFileContent>(`${DEPLOYED_PROFILES}/read-file`, {
    deployed_profile: deployedProfile,
    path,
  })
  return response.data
}
