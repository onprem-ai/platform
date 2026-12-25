/**
 * The two reads behind Show definition: a deploy profile's directory as a file tree, and
 * one file of it as text.
 *
 * The control plane decides everything about a file -- which editor language it is, and
 * whether it can be opened at all (its type and size) -- so the tree renders `viewable`
 * as it is and never infers it from a file name. A refusal carries the control plane's
 * own sentence, which the calling component renders verbatim through `formatApiError`.
 */

import axios from 'axios'
import type { CodeEditorLanguage } from '@/components/CodeEditor.vue'

export const LIST_DEPLOY_PROFILE_FILES_PATH = '/api/v1/model-catalog/deploy-profiles/list-files'
export const READ_DEPLOY_PROFILE_FILE_PATH = '/api/v1/model-catalog/deploy-profiles/read-file'
export const FIND_DEPLOY_PROFILE_BY_PATH_PATH = '/api/v1/model-catalog/deploy-profiles/find-by-path'

export interface DeployProfileFileNode {
  name: string
  /** Relative to the profile directory; what `readDeployProfileFile` takes. */
  path: string
  kind: 'directory' | 'file'
  size_bytes: number | null
  language: CodeEditorLanguage | null
  viewable: boolean
  children: DeployProfileFileNode[]
}

export interface DeployProfileFiles {
  model_catalog_id: string
  /** The profile's directory from the catalog repository's root: where its files are
   * in git and for the catalog file commands (catalogRepositoryFiles.ts). */
  deploy_profile_path: string
  /** The name the profile's card shows (display.name); null when the profile declares none. */
  deploy_profile_display_name: string | null
  /** The line the card shows under that name (display.subtitle); null when the author wrote none. */
  deploy_profile_display_subtitle: string | null
  /** Where the browser loads the logo the card shows; null when there is none to show. */
  deploy_profile_display_logo_url: string | null
  /** The profile's marker file. */
  marker_path: string
  /** The catalog revision the listing shows: a change names it as its base. */
  model_catalog_revision_id: string
  /** The file the view opens when the link names none; the control plane chooses it. */
  default_open_path: string
  files: DeployProfileFileNode[]
}

export interface DeployProfileFileContent {
  path: string
  language: CodeEditorLanguage
  content: string
}

export interface DeployProfileReference {
  modelCatalogId: string
  deployProfilePath: string
  /** The catalog commit to read the files at; absent or null reads the catalog's
   * current revision. */
  modelCatalogRevisionId?: string | null
}

/** The revision as a query parameter, or nothing for the catalog's current revision. */
function revisionParameter(profile: DeployProfileReference): { model_catalog_revision_id?: string } {
  return profile.modelCatalogRevisionId == null ? {} : { model_catalog_revision_id: profile.modelCatalogRevisionId }
}

export async function listDeployProfileFiles(
  profile: DeployProfileReference,
): Promise<DeployProfileFiles> {
  const response = await axios.get<DeployProfileFiles>(LIST_DEPLOY_PROFILE_FILES_PATH, {
    params: {
      model_catalog_id: profile.modelCatalogId,
      deploy_profile_path: profile.deployProfilePath,
      ...revisionParameter(profile),
    },
  })
  return response.data
}

export async function readDeployProfileFile(
  profile: DeployProfileReference,
  path: string,
): Promise<DeployProfileFileContent> {
  const response = await axios.get<DeployProfileFileContent>(READ_DEPLOY_PROFILE_FILE_PATH, {
    params: {
      model_catalog_id: profile.modelCatalogId,
      deploy_profile_path: profile.deployProfilePath,
      path,
      ...revisionParameter(profile),
    },
  })
  return response.data
}

/** Which deploy profile holds a repository path, and the path below its directory. */
export interface DeployProfileFoundByPath {
  model_catalog_id: string
  deploy_profile_path: string
  /** The rest of the path below the profile's directory; null when the path is the
   * directory itself. Not checked to exist. */
  path_in_profile: string | null
}

export async function findDeployProfileByPath(
  modelCatalogId: string,
  repositoryPath: string,
): Promise<DeployProfileFoundByPath> {
  const response = await axios.get<DeployProfileFoundByPath>(FIND_DEPLOY_PROFILE_BY_PATH_PATH, {
    params: { model_catalog_id: modelCatalogId, path: repositoryPath },
  })
  return response.data
}

/** The node of one path in a file tree, or undefined when the tree does not hold it. */
export function findFileNode(nodes: DeployProfileFileNode[], path: string): DeployProfileFileNode | undefined {
  for (const node of nodes) {
    if (node.path === path) return node
    const found = findFileNode(node.children, path)
    if (found) return found
  }
  return undefined
}

/** Every directory above a file, the outermost first. */
export function directoriesHolding(path: string): string[] {
  const segments = path.split('/').slice(0, -1)
  return segments.map((_, index) => segments.slice(0, index + 1).join('/'))
}
