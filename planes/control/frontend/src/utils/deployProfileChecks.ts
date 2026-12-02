/**
 * The deploy profile checker's report, as the control plane answers it
 * (`POST /api/v1/model-catalog/deploy-profiles/check`, #186). Information only: nothing
 * in it blocks a deploy. The frontend renders it and computes nothing from it.
 */

import axios from 'axios'

export const DEPLOY_PROFILE_CHECK_PATH = '/api/v1/model-catalog/deploy-profiles/check'

export type CheckSeverity = 'error' | 'warning' | 'hint'

export interface CheckProblem {
  rule_id: string
  severity: CheckSeverity
  file: string | null
  line: number | null
  message: string
  next_step: string | null
}

export interface CheckRuleResult {
  rule_id: string
  title: string
  reason: string | null
}

export interface CheckReport {
  deploy_profile_path: string | null
  model_catalog_revision_id: string | null
  problems: CheckProblem[]
  passed: CheckRuleResult[]
  not_checked: CheckRuleResult[]
  error_report_id: string | null
}

/** The report of one profile in a catalog, at the catalog's current revision. */
export async function fetchDeployProfileCheck(
  modelCatalogId: string,
  deployProfilePath: string,
): Promise<CheckReport> {
  const response = await axios.post<CheckReport>(DEPLOY_PROFILE_CHECK_PATH, {
    model_catalog_id: modelCatalogId,
    deploy_profile_path: deployProfilePath,
  })
  return response.data
}
