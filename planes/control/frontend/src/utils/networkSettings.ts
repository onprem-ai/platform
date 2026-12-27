/**
 * Every control-plane machine's addresses and ports, as the control plane answers them
 * (`GET /api/config/network-settings`), and a change of them. Field names exactly as sent.
 */

export const NETWORK_SETTINGS_PATH = '/api/config/network-settings'
export const CHANGE_NETWORK_SETTINGS_PATH = '/api/config/network-settings/change'

export type ApiTlsMode = 'https-only' | 'allow-http'

/** The names are those of the machine's config file, in lower case. */
export interface NetworkSettings {
  api_address: string | null
  api_https_port: number | null
  api_tls_mode: ApiTlsMode | null
  api_http_port: number | null
  node_connect_address: string | null
  node_connect_https_port: number | null
  admin_address: string | null
  admin_https_port: number | null
}

export type NetworkSettingName = keyof NetworkSettings

export type NetworkSettingsChangeState =
  | 'requested' | 'applying' | 'applied' | 'refused' | 'taken-back' | 'not-taken'

/** The last change asked for on one machine, and what became of it. */
export interface NetworkSettingsChange {
  change_id: string
  state: NetworkSettingsChangeState
  /** NAME=value as asked for; no value gives the setting its default. */
  settings: string[]
  message: string | null
  error_report_id: string | null
  /** ISO 8601. */
  requested_at: string
  ended_at: string | null
}

export type NetworkTransitionStepName =
  | 'apply-settings' | 'move-inference-nodes' | 'close-previous-node-port' | 'close-previous-web-ui-port'

/** One thing that still moves after a change. */
export interface NetworkTransitionStep {
  step: NetworkTransitionStepName
  state: 'waiting' | 'in-progress' | 'done' | 'overdue'
  now: string
  target: string
  /** Steps by their identifier, machines, inference nodes with their reason, or a sign-in. */
  waits_for: string[]
  /** ISO 8601; null without a limit, or before the step began. */
  ends_by: string | null
  /** null when it goes on by itself. */
  what_to_do: string | null
}

export interface NetworkTransition {
  steps: NetworkTransitionStep[]
}

export interface MachineNetworkSettings {
  control_plane_node_id: string
  hostname: string
  lan_addresses: string[]
  in_effect: NetworkSettings
  /** What the machine's config file sets; null without a file, or before it reported. */
  in_config_file: NetworkSettings | null
  /** Settings somebody edited in the file and did not apply. */
  edits_not_applied: string[]
  /** The web UI's port before a change, still open; null when none is. */
  previous_admin_https_port: number | null
  /** The port inference nodes connected to before a change, still open; null when none is. */
  previous_node_connect_https_port: number | null
  /** What still moves; null when nothing does. */
  transition: NetworkTransition | null
  /** Why the settings cannot be changed here now; null when they can. */
  changes_unavailable_reason: string | null
  last_change: NetworkSettingsChange | null
}

export interface NetworkSettingsView {
  /** By hostname. */
  control_plane_machines: MachineNetworkSettings[]
}

/** The answer of CHANGE_NETWORK_SETTINGS_PATH. */
export interface RequestedNetworkSettingsChange {
  control_plane_machines: {
    control_plane_node_id: string
    hostname: string
    change: NetworkSettingsChange
  }[]
  /** Where this control plane answers once the change is applied. */
  control_plane_url_after_change: string | null
  notes: string[]
}

/** One setting as people read it, on the card and in the dialog alike. */
export interface NetworkSettingField {
  name: NetworkSettingName
  label: string
  /** What an empty field means, shown in it. */
  default: string
  help: string
}

export const NETWORK_SETTING_FIELDS: NetworkSettingField[] = [
  {
    name: 'api_address',
    label: 'API address',
    default: 'The LAN addresses',
    help: 'The name or IP address API clients use, without https:// and without a port. Without it, they use the LAN addresses of the machine.',
  },
  {
    name: 'api_https_port',
    label: 'API port',
    default: '443',
    help: 'The HTTPS port of the API. Inference nodes use it too, unless they have their own port.',
  },
  {
    name: 'api_tls_mode',
    label: 'API encryption',
    default: 'HTTPS only',
    help: 'Plain HTTP is for API clients that cannot use HTTPS: API keys, prompts and answers cross the network without encryption.',
  },
  {
    name: 'api_http_port',
    label: 'Plain HTTP port',
    default: '80',
    help: 'The port of the API without encryption. It is open only while the API also allows plain HTTP.',
  },
  {
    name: 'node_connect_address',
    label: 'Inference node address',
    default: 'The LAN address',
    help: 'The name or IP address inference nodes connect to. Without it, they use the LAN address of the machine.',
  },
  {
    name: 'node_connect_https_port',
    label: 'Inference node port',
    default: 'The API port',
    help: 'The port inference nodes connect to. A port of its own lets a firewall treat inference nodes and API clients differently.',
  },
  {
    name: 'admin_address',
    label: 'Web UI address',
    default: 'The API address, else the LAN address',
    help: 'The name or IP address in links to this web UI.',
  },
  {
    name: 'admin_https_port',
    label: 'Web UI port',
    default: '3443',
    help: 'The port of this web UI, the control plane API and MCP.',
  },
]

export const API_TLS_MODE_LABELS: Record<ApiTlsMode, string> = {
  'https-only': 'HTTPS only',
  'allow-http': 'HTTPS, and plain HTTP (not encrypted)',
}

export const CHANGE_STATE_LABELS: Record<NetworkSettingsChangeState, string> = {
  requested: 'Waits for the machine',
  applying: 'Being applied',
  applied: 'Applied',
  refused: 'Refused, nothing changed',
  'taken-back': 'Did not work, taken back',
  'not-taken': 'Not made, the machine did not react',
}

export const TRANSITION_STEP_LABELS: Record<NetworkTransitionStepName, string> = {
  'apply-settings': 'Apply the settings',
  'move-inference-nodes': 'Move the inference nodes',
  'close-previous-node-port': 'Close the previous inference node port',
  'close-previous-web-ui-port': 'Close the previous web UI port',
}

export const TRANSITION_STATE_LABELS: Record<NetworkTransitionStep['state'], string> = {
  waiting: 'Waiting',
  'in-progress': 'In progress',
  done: 'Done',
  overdue: 'Overdue',
}

export function isOpenChange(change: NetworkSettingsChange | null): boolean {
  return change !== null && (change.state === 'requested' || change.state === 'applying')
}
