import { describe, expect, it } from 'vitest'
import {
  envFileVariablesDefinedTwice,
  type EnvFileVersionView,
  type EnvFileView,
} from '@/utils/envFileCommands'

function version(envFileVersionNumber: number, variableNames: string[]): EnvFileVersionView {
  return {
    env_file_version_id: `version-${envFileVersionNumber}`,
    env_file_version_number: envFileVersionNumber,
    env_file_sha256: 'c'.repeat(64),
    env_file_size_bytes: 1,
    env_file_variable_names: variableNames,
    created_at: '2026-09-06T09:00:00Z',
    created_by_username: null,
    deleted_at: null,
    deleted_by_username: null,
    pinned_by_inference_service_replica_ids: [],
  }
}

function envFile(envFileName: string, versions: EnvFileVersionView[]): EnvFileView {
  return {
    env_file_id: `id-${envFileName}`,
    env_file_name: envFileName,
    env_file_usage: 'variables',
    created_at: '2026-09-06T09:00:00Z',
    created_by_username: null,
    env_file_versions: versions,
  }
}

describe('envFileVariablesDefinedTwice', () => {
  it('flags a variable several attached files define, and the last one applies', () => {
    const definedTwice = envFileVariablesDefinedTwice([
      envFile('shared', [version(1, ['A', 'B'])]),
      envFile('engine', [version(1, ['B', 'C'])]),
      envFile('replica', [version(1, ['B'])]),
    ])
    expect(definedTwice).toEqual([{
      env_file_variable_name: 'B',
      defining_env_file_names: ['shared', 'engine', 'replica'],
      winning_env_file_name: 'replica',
    }])
  })

  it('reads each file at its newest version, the one a deploy pins', () => {
    expect(envFileVariablesDefinedTwice([
      envFile('shared', [version(1, ['A']), version(2, ['B'])]),
      envFile('engine', [version(1, ['A'])]),
    ])).toEqual([])
  })

  it('does not flag a variable one file defines twice itself', () => {
    expect(envFileVariablesDefinedTwice([envFile('shared', [version(1, ['A', 'A'])])])).toEqual([])
  })
})
