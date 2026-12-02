/**
 * The control plane's own version, as the browser shows it.
 *
 * The number is read from the control plane (`GET /api/version`) rather than baked into this
 * bundle at build time. Baking would label the page with the version of the frontend artifact,
 * which is built and upgraded separately from the API serving it -- so an operator could be told
 * "3.1.0" by a page talking to a 3.0.0 control plane. Read at runtime, the label can only ever
 * describe the control plane that answered.
 *
 * An inference node's version is a different number on a different page (`lifecycle_manager_version`
 * per node on Servers). The two are expected to differ while an upgrade rolls through, so nothing
 * here merges them into a single "cluster version".
 */
/** Shown until the control plane answers, and when it cannot be reached at all. Never blank. */
export const CONTROL_PLANE_VERSION_NOT_REPORTED = 'Not reported'
export function controlPlaneVersionLabel(controlPlaneVersion: string | null): string {
  return controlPlaneVersion || CONTROL_PLANE_VERSION_NOT_REPORTED
}

/** The hover text: the number it is, and the reason when there is no number to show. */
export function controlPlaneVersionTooltip(
  controlPlaneVersion: string | null,
  failureDetail: string | null,
): string {
  if (controlPlaneVersion) return `Control plane version ${controlPlaneVersion}`
  return failureDetail
    ? `Control plane version ${CONTROL_PLANE_VERSION_NOT_REPORTED.toLowerCase()} (${failureDetail})`
    : `Control plane version ${CONTROL_PLANE_VERSION_NOT_REPORTED.toLowerCase()}`
}
