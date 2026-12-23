/**
 * The files of a model catalog's own repository: list, read, commit, and duplicate a
 * deploy profile (`/api/v1/model-catalog/catalogs/files/*`). A commit is saved on the
 * catalog's branch and imported; the answer carries the new revision and the import's
 * outcome.
 */

import axios from 'axios'

import type { ModelCatalogView } from '@/utils/modelCatalogSources'

const FILES_PATH = '/api/v1/model-catalog/catalogs/files'

export interface RepositoryFileEntry {
  path: string
  size_bytes: number
}

export interface RepositoryFileList {
  model_catalog_id: string
  /** The commit listed; null when nothing was committed yet. */
  model_catalog_revision_id: string | null
  changes_accepted: boolean
  changes_refused_reason: string | null
  git_subdirectory: string | null
  files: RepositoryFileEntry[]
}

export interface RepositoryCommitResult {
  /** The new commit, saved whatever the import's outcome. */
  model_catalog_revision_id: string
  import_finished: boolean
  model_catalog: ModelCatalogView
  /** Only while the import still runs: how to wait for it. */
  import_pending_reason: string | null
}

/** A file to create or replace: a text file in `content`, a binary one in
 * `content_base64`. */
export type RepositoryFileWrite =
  | { path: string; content: string }
  | { path: string; content_base64: string }

export interface RepositoryCommit {
  model_catalog_id: string
  base_model_catalog_revision_id: string | null
  write_files?: RepositoryFileWrite[]
  delete_paths?: string[]
  message: string
}

export interface DuplicateDeployProfile {
  model_catalog_id: string
  deploy_profile_path: string
  target_model_catalog_id: string
  target_directory: string
  target_base_model_catalog_revision_id: string | null
  message?: string
}

/** A chosen file's bytes, base64-encoded as `content_base64` takes them. */
export function fileAsBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result).replace(/^[^,]*,/, ''))
    reader.onerror = () => reject(new Error(`The file ${file.name} could not be read: ${reader.error?.message}`))
    reader.readAsDataURL(file)
  })
}

export async function listRepositoryFiles(modelCatalogId: string): Promise<RepositoryFileList> {
  const response = await axios.get<RepositoryFileList>(`${FILES_PATH}/list`, {
    params: { model_catalog_id: modelCatalogId },
  })
  return response.data
}

export async function commitRepositoryFiles(commit: RepositoryCommit): Promise<RepositoryCommitResult> {
  const response = await axios.post<RepositoryCommitResult>(`${FILES_PATH}/commit`, commit)
  return response.data
}

export async function duplicateDeployProfile(duplicate: DuplicateDeployProfile): Promise<RepositoryCommitResult> {
  const response = await axios.post<RepositoryCommitResult>(`${FILES_PATH}/duplicate-deploy-profile`, duplicate)
  return response.data
}
