/**
 * The join token and the commands that add an inference node with it.
 *
 * An inference node joins only with a join token: single use, valid for 15 minutes,
 * created each time the Add Inference Node dialog opens. The control plane answers the
 * token together with both commands, assembled by the backend
 * (`/api/v1/inference-nodes/join-tokens/create`): the install command for a new
 * machine, and the connect command for an inference node already installed (adding a
 * removed node back). Both pin the control plane's root certificate by its fingerprint.
 * The frontend never reassembles either.
 */

import axios from 'axios'

/** One control-plane machine's address in the install and connect commands. */
export interface JoinTokenMachineAddress {
  control_plane_node_id: string
  hostname: string
  /** The host, with the machine's inference port only when it is not 443. */
  management_address: string
  /** The operator's manual address, or the machine's detected network address. */
  address_source: 'manual' | 'machine-lan-address'
}

export interface InferenceNodeJoinToken {
  join_token: string
  /** ISO 8601: when the control plane stops accepting the token. */
  expires_at: string
  ca_sha256: string
  /** Every control-plane machine's address, this machine first; the commands name
   * them all, comma-separated, in this order. */
  management_addresses: JoinTokenMachineAddress[]
  install_command: string
  /** The install command with the control plane's outbound proxy set in a line before it;
   * a sign-in is a placeholder. Null when the control plane has no outbound proxy. */
  install_command_with_outbound_proxy: string | null
  connect_command: string
}

/** A new join token, with the install and connect commands that use it. */
export async function createInferenceNodeJoinToken(): Promise<InferenceNodeJoinToken> {
  const response = await axios.post<InferenceNodeJoinToken>(
    '/api/v1/inference-nodes/join-tokens/create',
  )
  return response.data
}
