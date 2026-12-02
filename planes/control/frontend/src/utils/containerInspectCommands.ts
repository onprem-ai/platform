/**
 * The only module that knows the container inspect command URL.
 *
 * Command-oriented HTTP: the control plane asks the inference node about one container
 * of a replica it runs and answers with what the node read, on request. Nothing of it is
 * pushed on a live channel, because it is large and read only while a dialog is open.
 * Errors are rethrown untouched: the control plane's `detail` is the complete sentence
 * the calling component renders through `formatApiError`.
 */
import axios from 'axios'

export const CONTAINER_INSPECT_PATH = '/api/v1/inference-nodes/containers/inspect'

/** Mirrors the control-plane Pydantic `ContainerMountView` field-for-field. */
export interface ContainerMountView {
  /** The host path, as the container runtime reports it. */
  source: string
  /** The path inside the container. */
  destination: string
  read_only: boolean
  type: string
  /** The host filesystem the source lives on, as the inference node measured it;
   * empty when it could not find it. */
  filesystem_device: string
  filesystem_mount_point: string
  /** Null when the node could not measure the filesystem; the reason is
   * `filesystem_error`. */
  filesystem_total_bytes: number | null
  filesystem_available_bytes: number | null
  filesystem_error: string
}

/** Mirrors the control-plane Pydantic `ContainerInspectView` field-for-field. */
export interface ContainerInspectView {
  observed_at: string
  /** The container runtime's inspect as JSON text; every environment variable value is
   * already `<redacted>` on the inference node. */
  inspect_json: string
  process_titles: string[]
  processes: string[][]
  mounts: ContainerMountView[]
}

/** Mirrors `InspectContainerRequest`. */
export interface InspectContainerCommand {
  inference_node_id: string
  inference_service_replica_id: string
  /** The container's `ContainerStatusView.name`. */
  container_name: string
}

/** Ask the inference node about one container of a replica it runs. */
export async function inspectContainer(command: InspectContainerCommand): Promise<ContainerInspectView> {
  const response = await axios.post<ContainerInspectView>(CONTAINER_INSPECT_PATH, command)
  return response.data
}
