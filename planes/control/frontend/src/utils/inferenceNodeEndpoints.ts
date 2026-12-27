/**
 * Each control-plane machine's address for inference nodes, as the control plane
 * answers it (`GET /api/config/inference-node-endpoints`). Field names exactly as sent.
 */

export const INFERENCE_NODE_ENDPOINTS_PATH = '/api/config/inference-node-endpoints'

/** Ends a machine's change now, without the inference nodes that are still waited for. */
export const FINISH_ENDPOINT_CHANGE_PATH = '/api/config/inference-node-endpoints/finish-change'

/** The answer of FINISH_ENDPOINT_CHANGE_PATH. */
export interface FinishedInferenceNodeEndpointChange {
  control_plane_endpoint: string
  retired_endpoints: string[]
  inference_nodes_left_behind: InferenceNodeAddressCheck[]
  /** To run on the machine of each inference node that stays disconnected. */
  reconnect_command: string
}

export type ControlPlaneAddressMode = 'automatic' | 'manual'

/** Whether the inference node's connection to the control plane is up now. */
export type InferenceNodeConnectionStatus = 'connected' | 'disconnected' | 'lost'

/** The inference node's latest check of the new address, which failed. */
export interface NewEndpointCheck {
  /** ISO 8601; null when the node sent no usable time. */
  checked_at: string | null
  /** Why the node could not connect to the new address, complete. */
  failure_reason: string
}

/** An inference node that has not reported a passed check of the new address. */
export interface InferenceNodeAddressCheck {
  inference_node_id: string
  display_name: string
  connection_status: InferenceNodeConnectionStatus
  /** ISO 8601; null when the node never connected. */
  last_contact_at: string | null
  /** Its failed check of the new address; null when it has not checked it yet. */
  new_endpoint_check: NewEndpointCheck | null
  /** The announced addresses whose latest check passed; null before its first report. */
  reachable_endpoints: string[] | null
}

export interface ControlPlaneAddressChange {
  new_endpoint: string
  previous_endpoints: string[]
  /** ISO 8601: when the new endpoint was announced beside the previous ones. */
  started_at: string
  waiting_for_inference_nodes: InferenceNodeAddressCheck[]
}

/** One control-plane machine and its address for inference nodes. */
export interface ControlPlaneMachineEndpoint {
  control_plane_node_id: string
  hostname: string
  control_plane_address_mode: ControlPlaneAddressMode
  /** NODE_CONNECT_ADDRESS of the machine's config file; always null in automatic mode. */
  control_plane_address: string | null
  /** Automatic mode's address, the machine's own network address; null in manual mode,
   * or when none was detected. */
  control_plane_address_detected: string | null
  /** Automatic mode only, when no address was detected: the reason, in operator words. */
  control_plane_address_detection_unavailable_reason: string | null
  /** ISO 8601: when the machine last reported its detected address; null before. */
  lan_address_reported_at: string | null
  /** The address inference nodes are told to use now, in either mode; null when none. */
  control_plane_address_in_effect: string | null
  /** host:port every inference node connection to this machine dials; null while
   * there is no address, or it is not announced yet. */
  control_plane_endpoint: string | null
  /** An address change in progress; null when only the address in effect is used. */
  address_change: ControlPlaneAddressChange | null
  /** Why no other machine reaches the address in effect; null when nothing says so. */
  control_plane_address_warning: string | null
}

export interface InferenceNodeEndpoints {
  /** Every control-plane machine, by hostname. */
  control_plane_machines: ControlPlaneMachineEndpoint[]
}
