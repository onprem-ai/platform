/**
 * The gateway context the playground's panels send with: where to send, and the key to
 * send with it.
 *
 * The playground talks to the API gateway directly, exactly as a client would, with an
 * Authorization header, which is the point of a playground -- it exercises what a real
 * client experiences.
 *
 * The key comes two ways, and both land in the same seat. Pasting works for every key
 * and remains the path for any key whose secret was never stored: key lists never
 * return secrets -- a list that did would let anyone who can read the page use every
 * key -- so the working value can only come from the operator, who has it from the
 * key's creation response. Picking works only for keys made with "Store API secret
 * value" and only for administrators, because reading a stored copy back is the
 * reveal command and an administrator's act. Either way the value is memory and
 * nothing else -- no storage write, gone on reload.
 */

export interface PlaygroundGatewayApiKey {
  name: string
  key: string
}

export type PlaygroundGatewayEndpointType = 'lan' | 'public'

export interface PlaygroundGatewayEndpointOption {
  type: PlaygroundGatewayEndpointType
  label: string
  baseUrl: string
}

export interface PlaygroundGatewayContext {
  endpoint: PlaygroundGatewayEndpointOption
  apiKey: PlaygroundGatewayApiKey
}

/** The URL a passthrough panel's request goes to: the selected API gateway endpoint's
 * base URL, then the full API gateway path the control plane rendered
 * (`passthrough_smoke_test.path`). */
export function buildPassthroughRequestUrl(
  gatewayContext: PlaygroundGatewayContext,
  gatewayPath: string,
): string {
  return `${gatewayContext.endpoint.baseUrl.replace(/\/$/, '')}${gatewayPath}`
}
