/**
 * The only module that knows the alert notification command URLs.
 *
 * Command-oriented HTTP (`/api/v1/alert-notifications/<method>`). The Notifications
 * page edits three values: the Alertmanager configuration (readable with
 * `settings:read`), the notification templates (the same), and the secrets the
 * configuration refers to as `${NAME}` (shown and replaced only with the privileged
 * `alert-notification-secrets:reveal`).
 *
 * Every update replaces the whole value, sends the SHA-256 of the value it started
 * from (the control plane refuses a stale one with 409), and can be a dry run that
 * checks and stores nothing. Nothing here checks a configuration: the control plane
 * does, with Alertmanager's own tool, and a refusal is a 422 whose `detail` names the
 * reason. Errors are rethrown untouched for the calling component.
 */
import axios from 'axios'

export const ALERT_NOTIFICATIONS_COMMAND_PATH = '/api/v1/alert-notifications'

/** Whether Alertmanager runs what the control plane stores. */
export interface AppliedState {
  applied: boolean
  not_applied_reason: string | null
  error_report_id: string | null
}

/** Mirrors `AlertNotificationsConfigView`. */
export interface AlertNotificationsConfigView extends AppliedState {
  /** Null: none stored, and the shipped default runs. */
  alertmanager_config: string | null
  default_alertmanager_config: string
  alertmanager_config_sha256: string | null
  referenced_variable_names: string[]
  defined_variable_names: string[]
  unused_variable_names: string[]
  /** Whether the configuration in effect has a receiver that sends somewhere. */
  notification_configured: boolean
  secrets_note: string
}

/** Mirrors `AlertNotificationsTemplatesView`. */
export interface AlertNotificationsTemplatesView extends AppliedState {
  alertmanager_templates: string | null
  alertmanager_templates_sha256: string | null
  defined_template_names: string[]
}

/** Mirrors `RevealedAlertNotificationsSecrets`. */
export interface RevealedAlertNotificationsSecrets {
  alertmanager_dotenv: string
  alertmanager_dotenv_sha256: string
}

/** Mirrors `AlertNotificationsSecretsView`. */
export interface AlertNotificationsSecretsView extends AppliedState {
  defined_variable_names: string[]
  unused_variable_names: string[]
  alertmanager_dotenv_sha256: string
}

/** Mirrors `SentTestNotification`. */
export interface SentTestNotification {
  labels: Record<string, string>
  routed_receiver_names: string[]
  resolves_at: string | null
}

/** A 200 without the field the view is built on is an exception, never a blank page. */
function required<T>(data: unknown, key: string, path: string): T {
  if (typeof data !== 'object' || data === null || !(key in data)) {
    const bodyKeys =
      typeof data === 'object' && data !== null ? Object.keys(data).join(', ') || 'none' : typeof data
    throw new Error(`${path} returned no \`${key}\` (body keys: ${bodyKeys})`)
  }
  return data as T
}

export async function getAlertNotificationsConfig(): Promise<AlertNotificationsConfigView> {
  const configGetPath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/config/get`
  const response = await axios.post<unknown>(configGetPath, {})
  return required(response.data, 'default_alertmanager_config', configGetPath)
}

export async function updateAlertNotificationsConfig(
  alertmanagerConfig: string | null,
  expectedAlertmanagerConfigSha256: string | null,
  dryRun: boolean,
): Promise<AlertNotificationsConfigView> {
  const configUpdatePath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/config/update`
  const response = await axios.post<unknown>(configUpdatePath, {
    alertmanager_config: alertmanagerConfig,
    expected_alertmanager_config_sha256: expectedAlertmanagerConfigSha256,
    dry_run: dryRun,
  })
  return required(response.data, 'default_alertmanager_config', configUpdatePath)
}

export async function getAlertNotificationsTemplates(): Promise<AlertNotificationsTemplatesView> {
  const templatesGetPath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/templates/get`
  const response = await axios.post<unknown>(templatesGetPath, {})
  return required(response.data, 'defined_template_names', templatesGetPath)
}

export async function updateAlertNotificationsTemplates(
  alertmanagerTemplates: string | null,
  expectedAlertmanagerTemplatesSha256: string | null,
  dryRun: boolean,
): Promise<AlertNotificationsTemplatesView> {
  const templatesUpdatePath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/templates/update`
  const response = await axios.post<unknown>(templatesUpdatePath, {
    alertmanager_templates: alertmanagerTemplates,
    expected_alertmanager_templates_sha256: expectedAlertmanagerTemplatesSha256,
    dry_run: dryRun,
  })
  return required(response.data, 'defined_template_names', templatesUpdatePath)
}

/** Recorded in the audit log by the control plane. */
export async function revealAlertNotificationsSecrets(): Promise<RevealedAlertNotificationsSecrets> {
  const secretsRevealPath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/secrets/reveal`
  const response = await axios.post<unknown>(secretsRevealPath, {})
  return required(response.data, 'alertmanager_dotenv', secretsRevealPath)
}

export async function updateAlertNotificationsSecrets(
  alertmanagerDotenv: string,
  expectedAlertmanagerDotenvSha256: string,
  dryRun: boolean,
): Promise<AlertNotificationsSecretsView> {
  const secretsUpdatePath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/secrets/update`
  const response = await axios.post<unknown>(secretsUpdatePath, {
    alertmanager_dotenv: alertmanagerDotenv,
    expected_alertmanager_dotenv_sha256: expectedAlertmanagerDotenvSha256,
    dry_run: dryRun,
  })
  return required(response.data, 'defined_variable_names', secretsUpdatePath)
}

export async function sendTestNotification(
  labels: Record<string, string> | null,
  dryRun: boolean,
): Promise<SentTestNotification> {
  const sendTestNotificationPath = `${ALERT_NOTIFICATIONS_COMMAND_PATH}/send-test-notification`
  const response = await axios.post<unknown>(sendTestNotificationPath, { labels, dry_run: dryRun })
  return required(response.data, 'routed_receiver_names', sendTestNotificationPath)
}
