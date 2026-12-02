/**
 * The only module that knows the env file command URLs.
 *
 * Command-oriented HTTP (`/api/v1/env-files/<method>`): listing is open to every
 * signed-in operator and never carries a value; creating, saving a new version,
 * renaming, revealing and deleting a version are administrator commands, and the
 * control plane records each in the audit log. Errors are rethrown untouched: the
 * control plane's `detail` is a complete operator-facing sentence the calling
 * component renders through `formatApiError`.
 *
 * The list envelope key is pinned here: a 200 without `env_files` is an exception,
 * never an empty list, so an empty Env files tab is always really empty.
 */
import axios from 'axios'

export const ENV_FILES_COMMAND_PATH = '/api/v1/env-files'

/** The characters an env file name may use; the name is the filename a replica sees,
 * extension included. '.' and '..' match and are refused by the control plane. */
export const ENV_FILE_NAME_PATTERN = /^[A-Za-z0-9._-]{1,128}$/

/** How a replica uses an env file, fixed when it is made: `variables` reads its
 * `KEY=value` lines into the containers' environment; `mounted` puts the file into the
 * containers, read-only, at a container path chosen when it is attached to a replica. */
export type EnvFileUsage = 'variables' | 'mounted'

/** Mirrors the control-plane Pydantic `EnvFileVersionView`: identifying, never readable. */
export interface EnvFileVersionView {
  env_file_version_id: string
  env_file_version_number: number
  env_file_sha256: string
  env_file_size_bytes: number
  /** The variables the version defines, in file order; empty once it is deleted. */
  env_file_variable_names: string[]
  created_at: string
  created_by_username: string | null
  deleted_at: string | null
  deleted_by_username: string | null
  pinned_by_inference_service_replica_ids: string[]
}

/** Mirrors `EnvFileView`: one env file with every version, newest last. */
export interface EnvFileView {
  env_file_id: string
  /** The filename a replica sees, extension included. */
  env_file_name: string
  env_file_usage: EnvFileUsage
  created_at: string
  created_by_username: string | null
  env_file_versions: EnvFileVersionView[]
}

/** Mirrors `RevealedEnvFileVersion`: one version's text, by an administrator's act. */
export interface RevealedEnvFileVersion {
  env_file_id: string
  env_file_name: string
  env_file_version_number: number
  env_file_sha256: string
  env_file_text: string
}

/** The version a deploy or a restart pins: the newest one. */
export function newestEnvFileVersion(envFile: EnvFileView): EnvFileVersionView | null {
  return envFile.env_file_versions.at(-1) ?? null
}

export async function listEnvFiles(): Promise<EnvFileView[]> {
  const response = await axios.get<Partial<Record<'env_files', unknown>>>(
    `${ENV_FILES_COMMAND_PATH}/list`,
  )
  const envFiles = response.data?.env_files
  if (!Array.isArray(envFiles)) {
    const bodyKeys =
      typeof response.data === 'object' && response.data !== null
        ? Object.keys(response.data).join(', ') || 'none'
        : typeof response.data
    throw new Error(
      `${ENV_FILES_COMMAND_PATH}/list returned no \`env_files\` array (body keys: ${bodyKeys}), ` +
        'so the env files cannot be listed',
    )
  }
  return envFiles as EnvFileView[]
}

export async function createEnvFile(
  envFileName: string,
  envFileUsage: EnvFileUsage,
  envFileText: string,
): Promise<EnvFileView> {
  const response = await axios.post<EnvFileView>(`${ENV_FILES_COMMAND_PATH}/create`, {
    env_file_name: envFileName,
    env_file_usage: envFileUsage,
    env_file_text: envFileText,
  })
  return response.data
}

/** Saves the next version. `basedOnEnvFileVersionNumber` is the newest version the
 * editor showed; the control plane refuses the save when another landed in between. */
export async function createEnvFileVersion(
  envFileId: string,
  basedOnEnvFileVersionNumber: number,
  envFileText: string,
): Promise<EnvFileView> {
  const response = await axios.post<EnvFileView>(`${ENV_FILES_COMMAND_PATH}/create-version`, {
    env_file_id: envFileId,
    based_on_env_file_version_number: basedOnEnvFileVersionNumber,
    env_file_text: envFileText,
  })
  return response.data
}

export async function renameEnvFile(envFileId: string, envFileName: string): Promise<EnvFileView> {
  const response = await axios.post<EnvFileView>(`${ENV_FILES_COMMAND_PATH}/rename`, {
    env_file_id: envFileId,
    env_file_name: envFileName,
  })
  return response.data
}

export async function revealEnvFileVersion(envFileVersionId: string): Promise<RevealedEnvFileVersion> {
  const response = await axios.post<RevealedEnvFileVersion>(`${ENV_FILES_COMMAND_PATH}/reveal`, {
    env_file_version_id: envFileVersionId,
  })
  return response.data
}

export async function deleteEnvFileVersion(envFileVersionId: string): Promise<EnvFileView> {
  const response = await axios.post<EnvFileView>(`${ENV_FILES_COMMAND_PATH}/delete-version`, {
    env_file_version_id: envFileVersionId,
  })
  return response.data
}

/** A variable more than one attached env file defines, and the file whose value the
 * container gets: the last one in attachment order, the way Compose reads them. */
export interface EnvFileVariableDefinedTwice {
  env_file_variable_name: string
  defining_env_file_names: string[]
  winning_env_file_name: string
}

/** Every variable two or more of the attached env files define, in attachment order.
 * Attachments are the env files in the plan's `env_file:` order; each is read at its
 * newest version, the one a deploy pins. */
export function envFileVariablesDefinedTwice(
  attachedEnvFiles: EnvFileView[],
): EnvFileVariableDefinedTwice[] {
  const definingEnvFileNamesByVariableName = new Map<string, string[]>()
  for (const envFile of attachedEnvFiles) {
    const newest = newestEnvFileVersion(envFile)
    for (const variableName of new Set(newest?.env_file_variable_names ?? [])) {
      const defining = definingEnvFileNamesByVariableName.get(variableName) ?? []
      defining.push(envFile.env_file_name)
      definingEnvFileNamesByVariableName.set(variableName, defining)
    }
  }
  const definedTwice: EnvFileVariableDefinedTwice[] = []
  for (const [variableName, definingEnvFileNames] of definingEnvFileNamesByVariableName) {
    if (definingEnvFileNames.length > 1) {
      definedTwice.push({
        env_file_variable_name: variableName,
        defining_env_file_names: definingEnvFileNames,
        winning_env_file_name: definingEnvFileNames.at(-1) as string,
      })
    }
  }
  return definedTwice
}
