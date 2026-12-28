import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api'

/** The silence that holds an alert instance's notifications (an Alertmanager silence).
 * acknowledged: held while the alert is active, ended about 15 minutes after it
 * resolves. silenced: held until ends_at, whatever the alert does. */
export interface AlertSilence {
  silence_id: string
  kind: 'acknowledged' | 'silenced'
  created_by: string
  comment: string
  starts_at: string
  ends_at: string
}

export interface ActiveAlert {
  labels: Record<string, string>
  value: number | null
  active_at: string
  // firing or pending -- the rule-level state only reflects the worst instance
  state: string
  // Template-rendered per instance ({{ $labels.x }} substituted), unlike
  // rule.description which is the raw template
  annotations: Record<string, string>
  // Absent when no silence holds the instance
  silence?: AlertSilence | null
}

export interface AlertRule {
  name: string
  state: string
  for_seconds: number
  // The rule's severity label; null when the rule declares none (it still counts
  // as an error, never as expected).
  severity: string | null
  // Expected rules (explicit severity info/none, e.g. the Watchdog heartbeat)
  // may fire without being an error -- rendered muted, excluded from error
  // counts. Classified by the backend, not derived here.
  is_expected: boolean
  summary: string
  active_alerts: ActiveAlert[]
  // Only present with include_definitions=true (the API defaults to a
  // compact response; the AlertsPage renders definitions, so it opts in)
  expression?: string
  description?: string
}

export interface AlertRuleGroup {
  name: string
  rules: AlertRule[]
}

export interface AlertRulesResponse {
  groups: AlertRuleGroup[]
  notification_configured: boolean
  // Why the silences could not be read; absent when they could. The instances are
  // then shown as not held.
  silence_state_error?: string | null
}

/** Acknowledge one active instance: held while it is active. */
export async function acknowledgeAlert(labels: Record<string, string>, comment: string): Promise<AlertSilence> {
  const response = await axios.post<AlertSilence>(`${API_BASE}/v1/alerts/acknowledge`, { labels, comment })
  return response.data
}

/** Silence one active instance for a fixed time. */
export async function silenceAlert(
  labels: Record<string, string>,
  durationMinutes: number,
  comment: string,
): Promise<AlertSilence> {
  const response = await axios.post<AlertSilence>(`${API_BASE}/v1/alerts/silence`, {
    labels,
    duration_minutes: durationMinutes,
    comment,
  })
  return response.data
}

/** End an acknowledgement or a silence now. */
export async function endAlertSilence(silenceId: string): Promise<AlertSilence> {
  const response = await axios.post<AlertSilence>(`${API_BASE}/v1/alerts/end-silence`, {
    silence_id: silenceId,
  })
  return response.data
}

export function useAlerts() {
  const groups: Ref<AlertRuleGroup[]> = ref([])
  const notificationConfigured: Ref<boolean> = ref(true)
  const silenceStateError: Ref<string | null> = ref(null)
  const loading = ref(false)
  const error: Ref<string | null> = ref(null)

  const fetchAlertRules = async (): Promise<void> => {
    loading.value = true
    error.value = null
    try {
      const response = await axios.get<AlertRulesResponse>(
        `${API_BASE}/v1/alerts/rules`,
        // The page renders expressions and descriptions, so it opts into the
        // full payload; the API default is compact
        { params: { include_definitions: true } }
      )
      groups.value = response.data.groups
      notificationConfigured.value = response.data.notification_configured
      silenceStateError.value = response.data.silence_state_error ?? null
    } catch (err: unknown) {
      error.value = formatApiErrorWithReport(err)
      console.error('Failed to fetch alert rules:', err)
    } finally {
      loading.value = false
    }
  }

  return {
    groups,
    notificationConfigured,
    silenceStateError,
    loading,
    error,
    fetchAlertRules,
  }
}
