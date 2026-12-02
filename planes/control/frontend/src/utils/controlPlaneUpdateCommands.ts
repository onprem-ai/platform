/**
 * The control plane's own software update: the offer, the request, and the status.
 *
 * The control plane decides everything -- which release is offered, whether an update
 * can start here and why not, what the update-job's phase means; these functions only
 * carry its answers.
 */
import axios from 'axios'

const CONTROL_PLANE_COMMAND_PATH = '/api/v1/control-plane'

export interface ControlPlaneSoftwareUpdateOffer {
  version: string
  manifest_sha256: string
  suffix: string
  installed_version: string
}

export interface ControlPlaneSoftwareUpdateAttempt {
  control_plane_software_update_request_id: string
  from_version: string
  target_version: string
  requested_by: string | null
  requested_at: string
  outcome: string | null
  outcome_message: string | null
  finished_at: string | null
  error_report_id: string | null
}

export interface ControlPlaneSoftwareUpdateProgress {
  control_plane_software_update_request_id: string
  phase: string
  message: string
  updated_at: string
}

/** Everything the card shows. `update_unavailable_reason` is the control plane's one
 * decision: null when the offered release can be started now, otherwise why not. */
export interface ControlPlaneSoftwareUpdateStatus {
  installed_version: string
  offered: ControlPlaneSoftwareUpdateOffer | null
  offer_unavailable_reason: string | null
  update_unavailable_reason: string | null
  in_progress: ControlPlaneSoftwareUpdateProgress | null
  attempts: ControlPlaneSoftwareUpdateAttempt[]
}

export async function fetchControlPlaneSoftwareUpdateStatus(): Promise<ControlPlaneSoftwareUpdateStatus> {
  const response = await axios.get<ControlPlaneSoftwareUpdateStatus>(
    `${CONTROL_PLANE_COMMAND_PATH}/software-updates/status`,
  )
  return response.data
}

/** Start the control plane's update to the offered release, exactly as offered. */
export async function requestControlPlaneSoftwareUpdate(
  offer: ControlPlaneSoftwareUpdateOffer,
): Promise<ControlPlaneSoftwareUpdateAttempt> {
  const response = await axios.post<ControlPlaneSoftwareUpdateAttempt>(
    `${CONTROL_PLANE_COMMAND_PATH}/request-software-update`,
    { version: offer.version, manifest_sha256: offer.manifest_sha256 },
  )
  return response.data
}

/** The operator's words for the update-job's phases and outcomes. */
export const CONTROL_PLANE_UPDATE_PHASE_LABELS: Record<string, string> = {
  downloading: 'Downloading',
  migrating: 'Updating the database',
  switching: 'Switching',
  verifying: 'Checking the new version',
  healthy: 'Updated',
  failed: 'Failed',
  'rolled-back': 'Went back to the previous version',
}

export function controlPlaneUpdatePhaseLabel(phase: string | null): string {
  if (phase === null) return 'In progress'
  return CONTROL_PLANE_UPDATE_PHASE_LABELS[phase] ?? phase
}
