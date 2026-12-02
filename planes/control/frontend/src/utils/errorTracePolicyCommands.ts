/**
 * The only module that knows the error trace policy command URLs.
 *
 * Command-oriented HTTP (`/api/v1/settings/error-trace-policy/<method>`). `get` answers
 * the complete ordered list of rules the control plane applies (the first rule that
 * matches a failed request decides): the administrator's stored rules first, then the
 * shipped defaults, each with the warnings the control plane computed for it. `update`
 * replaces the stored rules (administrator only) and answers the same list.
 *
 * Nothing here validates a rule or computes a warning: the control plane does both,
 * and a refusal is a 422 whose `detail` names each problem by the rule's index. Errors
 * are rethrown untouched for the calling component.
 */
import axios from 'axios'

export type ErrorTraceCaller = 'ui' | 'api' | 'mcp' | '*'
export type ErrorTraceAuthentication = 'authenticated' | 'unauthenticated' | 'rejected' | '*'
export type ErrorTraceLogLevel = 'off' | 'info' | 'warning' | 'error'
export type ErrorTraceRuleSource = 'stored' | 'shipped_default'

/** One rule as the administrator stores it: what it matches and what it leaves. */
export interface ErrorTraceRule {
  caller: ErrorTraceCaller
  authentication: ErrorTraceAuthentication
  status: string
  path: string
  error_report: boolean
  audit: boolean
  metric: boolean
  log_level: ErrorTraceLogLevel
}

/** One rule as the control plane applies it: its place in the order, where it came
 * from, and the warnings that name what it gives up. */
export interface ErrorTraceRuleView extends ErrorTraceRule {
  position: number
  source: ErrorTraceRuleSource
  warnings: string[]
}

export interface ErrorTracePolicyView {
  rules: ErrorTraceRuleView[]
}

/** A 200 without the `rules` array is an exception, never an empty list. */
function policyOf(data: unknown, path: string): ErrorTracePolicyView {
  const rules = (data as Partial<Record<string, unknown>> | null)?.rules
  if (!Array.isArray(rules)) {
    const bodyKeys =
      typeof data === 'object' && data !== null ? Object.keys(data).join(', ') || 'none' : typeof data
    throw new Error(
      `${path} returned no \`rules\` array (body keys: ${bodyKeys}), so the error trace ` +
        'policy cannot be shown',
    )
  }
  return { rules: rules as ErrorTraceRuleView[] }
}

export async function getErrorTracePolicy(): Promise<ErrorTracePolicyView> {
  const response = await axios.post<unknown>('/api/v1/settings/error-trace-policy/get', {})
  return policyOf(response.data, '/api/v1/settings/error-trace-policy/get')
}

/** Replaces the stored rules, in order. The shipped defaults are not sent. */
export async function updateErrorTracePolicy(rules: ErrorTraceRule[]): Promise<ErrorTracePolicyView> {
  const response = await axios.post<unknown>('/api/v1/settings/error-trace-policy/update', { rules })
  return policyOf(response.data, '/api/v1/settings/error-trace-policy/update')
}
