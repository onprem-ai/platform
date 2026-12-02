/**
 * The only module that knows the operator surface command URL.
 *
 * `/api/v1/operator-surfaces/list` answers, per operator operation of the control
 * plane, which surfaces reach it: the admin UI, the HTTP API (OpenAPI), the MCP
 * endpoint, and the command line. The control plane computes every cell; the page
 * renders them. Errors are rethrown untouched for `formatApiError`.
 */
import axios from 'axios'

export const OPERATOR_SURFACES_LIST_PATH = '/api/v1/operator-surfaces/list'

/** Mirrors the control-plane Pydantic `McpArgumentView`. */
export interface McpArgumentView {
  name: string
  /** The JSON Schema type in words, as the control plane writes it. */
  type: string
  required: boolean
  description: string | null
}

/** Mirrors the control-plane Pydantic `McpOperationView`: what an agent reads. */
export interface McpOperationView {
  area: string
  area_title: string
  operation: string
  tool: string
  flat_tool: string
  only_reads: boolean
  destructive: boolean
  description: string
  arguments: McpArgumentView[]
}

/** Mirrors the control-plane Pydantic `OperatorSurfaceRow`. */
export interface OperatorSurfaceRow {
  group: 'http' | 'websocket'
  /** `POST /api/v1/...` for HTTP, the channel name for WebSocket. */
  operation: string
  summary: string | null
  /** What running it does; null for a live channel, which is subscribed to. */
  effect: 'read_only' | 'changes_state' | 'destructive' | null
  /** The effect in the control plane's words; null exactly when `effect` is. */
  effect_label: string | null
  /** What the effect means, or why a live channel has none. */
  effect_explanation: string
  admin_ui: boolean
  openapi: boolean
  mcp: boolean
  cli: boolean
  /** What an agent reads about it over MCP; null exactly when `mcp` is false. */
  mcp_operation: McpOperationView | null
}

/** Mirrors `OperatorSurfaceArea`: one MCP area and its operations. */
export interface OperatorSurfaceArea {
  /** The MCP area; null for the operations MCP does not offer. */
  area: string | null
  /** The heading the table draws; null for an area drawn without one. */
  title: string | null
  operations: OperatorSurfaceRow[]
}

/** Mirrors `OperatorSurfaceGroup`: HTTP or WebSocket, as the table draws it. */
export interface OperatorSurfaceGroup {
  group: 'http' | 'websocket'
  title: string
  areas: OperatorSurfaceArea[]
}

/** Mirrors `OperatorSurfaceListResponse`: the operations, and the addresses a client
 * sends them to, on the address the browser reached the control plane at. Each
 * address is null when the control plane could not tell that address. */
export interface OperatorSurfaceList {
  groups: OperatorSurfaceGroup[]
  http_api_base_url: string | null
  openapi_document_url: string | null
  mcp_endpoint_url: string | null
}

/** Every operation, grouped and ordered by the control plane as the table draws it,
 * and the addresses to send them to. */
export async function listOperatorSurfaces(): Promise<OperatorSurfaceList> {
  const response = await axios.get<unknown>(OPERATOR_SURFACES_LIST_PATH)
  const groups = (response.data as { groups?: unknown } | null)?.groups
  if (!Array.isArray(groups)) {
    throw new Error(
      `${OPERATOR_SURFACES_LIST_PATH} returned no \`groups\` array, so the operator ` +
        'surfaces cannot be listed',
    )
  }
  return response.data as OperatorSurfaceList
}
