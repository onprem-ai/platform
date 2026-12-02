import { ref, type Ref } from 'vue'
import axios from 'axios'
import { formatApiErrorWithReport } from '@/utils/error'

const API_BASE = '/api'

export interface ActiveAlert {
  labels: Record<string, string>
  value: string
  active_at: string
  // firing or pending -- the rule-level state only reflects the worst instance
  state: string
  // Template-rendered per instance ({{ $labels.x }} substituted), unlike
  // rule.description which is the raw template
  annotations: Record<string, string>
}

export interface AlertRule {
  name: string
  state: string
  for_duration: string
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
}

export function useAlerts() {
  const groups: Ref<AlertRuleGroup[]> = ref([])
  const notificationConfigured: Ref<boolean> = ref(true)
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
    loading,
    error,
    fetchAlertRules,
  }
}
