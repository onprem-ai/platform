/**
 * The Updates page's two lists, as the control plane decides them, each its own read
 * (`GET /api/v1/software-updates/control-plane-machines` and `.../inference-nodes`):
 * every control-plane machine and every inference node, each row with the same shared
 * facts. The page renders them and
 * computes nothing: whether an update is available and why Update cannot run are the
 * control plane's answers.
 */
import axios from 'axios'
import type { OperatorConnectionStatus } from '@/types'

/** The facts both tables share, in the column order both tables use. */
export interface SoftwareComponentView {
  name: string
  ip_address: string | null
  current_version: string | null
  /** The release Update would install; null when there is none to install. */
  update_available: string | null
  /** Why there is none to install ("Up to date", or why the offer could not be read). */
  update_available_reason: string | null
  /** The update's state in operator words; null when never updated from here. */
  status: string | null
  /** What happened and the next step, for an update that did not reach its release. */
  status_message: string | null
  /** Why Update cannot run now; null when it can. */
  update_unavailable_reason: string | null
}

export interface ControlPlaneMachineView extends SoftwareComponentView {
  control_plane_node_id: string
  /** Why update_available is not the newest release, as the release server says (a
   * control plane never skips a minor release). Null when it gives no reason. */
  update_step_reason: string | null
}

export interface InferenceNodeSoftwareView extends SoftwareComponentView {
  inference_node_id: string
  /** The raw connection status, kept for diagnosis. */
  connection_status: string
  /** The connection as the operator reads it: the Connection column. */
  operator_connection_status: OperatorConnectionStatus
  /** The update_required state: the node's software is too old for this control
   * plane, which changes nothing on it until it is updated. */
  update_required: boolean
  /** What happened, why and the next step for a node in that state; null otherwise. */
  update_required_reason: string | null
  /** Why Update puts this node into maintenance first (its models stop for the update);
   * null when the update keeps them running, or there is none to install. */
  maintenance_for_update_reason: string | null
}

/** The control-plane machines' table: its own read, so it fills the moment it answers. */
export async function fetchControlPlaneMachineSoftware(): Promise<ControlPlaneMachineView[]> {
  const response = await axios.get<{ control_plane_machines: ControlPlaneMachineView[] }>(
    '/api/v1/software-updates/control-plane-machines',
  )
  return response.data.control_plane_machines
}

/** The inference nodes' table: its own read, independent of the machines'. */
export async function fetchInferenceNodeSoftware(): Promise<InferenceNodeSoftwareView[]> {
  const response = await axios.get<{ inference_nodes: InferenceNodeSoftwareView[] }>(
    '/api/v1/software-updates/inference-nodes',
  )
  return response.data.inference_nodes
}
