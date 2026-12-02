/**
 * The only module that knows the outbound proxy URLs.
 *
 * `GET /api/config/outbound-proxy` and `POST .../check-destinations`. Which proxy
 * the control plane uses, which destinations it reaches without the proxy, the
 * command that changes them, and what a check of each destination found are the
 * control plane's answers, read from the control-plane backend instance's own
 * environment; nothing here decides them. The check needs the write permission,
 * because it sends the proxy's sign-in and traffic outside the machine. Errors are
 * rethrown untouched: the control plane's `detail` is a complete operator-facing
 * sentence.
 */
import axios from 'axios'

export const OUTBOUND_PROXY_PATH = '/api/config/outbound-proxy'

/** One outside destination the control plane itself reaches: the software release
 * server, the license server, or model storage. */
export type OutboundDestination = 'software-release-server' | 'license-server' | 'model-storage'

/** Mirrors the control plane's `OutboundProxyView`: read-only, so the change command
 * it carries is the way to change the values. */
export interface OutboundProxyView {
  /** The control-plane backend instance whose environment holds these values. */
  cp_backend_instance_id: string
  /** The forward proxy every outbound connection of the control plane goes through.
   * Null when no proxy is set: every connection goes directly. The control plane
   * sends it with the user name and password already replaced by [REDACTED]. */
  proxy_url: string | null
  /** The destinations reached without the proxy, as the operator saved them. */
  proxy_exceptions: string[]
  /** The command that applies changed proxy settings (the lines HTTPS_PROXY and
   * NO_PROXY of the config file), run on the control plane's machine. */
  change_command: string
}

/** Mirrors the control plane's `OutboundDestinationCheck`. */
export interface OutboundDestinationCheck {
  destination: OutboundDestination
  /** The exact address the check requested, from the control plane's settings. */
  checked_url: string
  /** Whether the destination answered with a certificate the control plane
   * verified; any HTTP status counts, because the check proves the connection. */
  reachable: boolean
  /** What happened, and on failure the next step, in the control plane's words. */
  message: string
  /** The error report the failed check wrote; null when the check succeeded. */
  error_report_id: string | null
}

/** Mirrors the control plane's `OutboundProxyDestinationsCheck`: what one check of
 * every outside destination found. Nothing is saved. */
export interface OutboundProxyDestinationsCheck {
  /** The control-plane backend instance that made the checks. */
  cp_backend_instance_id: string
  /** Whether the checked requests go through the control plane's forward proxy. */
  through_proxy: boolean
  destinations: OutboundDestinationCheck[]
}

export async function getOutboundProxy(): Promise<OutboundProxyView> {
  const response = await axios.get<OutboundProxyView>(OUTBOUND_PROXY_PATH)
  return response.data
}

/** Checks every outside destination the control plane itself reaches, one request
 * each, through the proxy its environment holds. Takes no parameters and saves
 * nothing. */
export async function checkOutboundProxyDestinations(): Promise<OutboundProxyDestinationsCheck> {
  const response = await axios.post<OutboundProxyDestinationsCheck>(
    `${OUTBOUND_PROXY_PATH}/check-destinations`,
  )
  return response.data
}
