/**
 * The only module that knows the certificate URLs (`/api/certificates/...`).
 *
 * What the card shows, which source a surface uses, whether a certificate covers the
 * addresses it must, and how far a root rotation is are the control plane's answers;
 * nothing here decides them. Every change needs an administrator in a browser session
 * and their password, except the additional names (an administrator, no password). Errors are rethrown untouched: the control plane's `detail` is a
 * complete operator-facing sentence.
 */
import axios from 'axios'

const CERTIFICATES_LIST_PATH = '/api/certificates/list'
/** The root CA's public certificate, PEM: what Download Root CA saves. */
const ROOT_CERTIFICATE_PATH = '/api/certificates/ca.crt'
const ROTATE_ROOT_PATH = '/api/certificates/rotate-root'
const UPLOAD_PATH = '/api/certificates/upload'
const SET_SOURCE_PATH = '/api/certificates/set-source'
const SET_ADDITIONAL_NAMES_PATH = '/api/certificates/set-additional-names'
const SET_MINIMUM_TLS_VERSION_PATH = '/api/certificates/set-minimum-tls-version'

/** issued is Built-in (from this control plane's root); provisioned is Installer files. */
export type CertificateSource = 'issued' | 'uploaded' | 'provisioned'
export type Surface = 'edge-control-plane' | 'edge-inference-api'

/** Mirrors the control plane's `RootCertificateInfo`. */
export interface RootCertificateInfo {
  common_name: string
  download_filename: string
  sha256_fingerprint: string
  subject: string
  issuer: string
  not_valid_before: string
  not_valid_after: string
}

/** Mirrors the control plane's `PublicCertificateView`. */
export interface PublicCertificateView {
  endpoint: Surface
  surface: string
  certificate_source: CertificateSource
  subject_alternative_names: string[]
  not_valid_after: string | null
  sha256_fingerprint: string | null
  uploaded_available: boolean
  provisioned_available: boolean
  provisioned_files_read_at: string | null
  provisioned_files_not_in_use: boolean
  uncovered_machine_addresses: string[]
}

/** Mirrors the control plane's `IssuedCertificateView`. */
export interface IssuedCertificateView {
  issued_certificate_id: string
  certificate_kind: 'server' | 'inference-node'
  endpoint: string | null
  inference_node_id: string | null
  inference_node_display_name: string | null
  source: string
  issued_by_root: string | null
  /** Lowercase hex. */
  serial_number: string
  subject_alternative_names: string[]
  issued_at: string
  not_valid_before: string
  not_valid_after: string
  /** Null when not revoked. */
  revoked_at: string | null
  /** expiring: a certificate renewed automatically is past its renewal point and not
   * renewed; an uploaded or provisioned one expires within 30 days. expired and
   * revoked appear only in the list with include_revoked. */
  state: 'valid' | 'expiring' | 'expired' | 'revoked'
  /** The state in the operator's words, from the control plane. */
  state_detail: string
}

export interface RotationWaitingInferenceNode {
  inference_node_id: string
  display_name: string | null
  connection_status: string | null
  last_contact_at: string | null
}

/** Mirrors the control plane's `RotationProgressView`. */
export interface RotationProgressView {
  in_progress: boolean
  previous_root_common_name: string | null
  previous_root_sha256_fingerprint: string | null
  inference_nodes_total: number
  inference_nodes_on_new_root: number
  waiting_inference_nodes: RotationWaitingInferenceNode[]
  server_certificates_on_new_root: boolean
  certificates_still_on_previous_root: number
  summary: string
}

export type EdgePort = 'inference_port' | 'control_plane_port'
export type MinimumTlsVersion = '1.2' | '1.3'

/** Mirrors the control plane's `PortMinimumTlsVersion`. */
export interface PortMinimumTlsVersion {
  port: EdgePort
  minimum_tls_version: MinimumTlsVersion
  /** default (nothing chosen: 1.2), stored (this page) or deployment (the port's
   * variable; this page cannot change it). */
  source: 'default' | 'stored' | 'deployment'
  /** The value stored on this page; null means the default applies. */
  stored_minimum_tls_version: MinimumTlsVersion | null
  /** The deployment's variable for this port, named when it is the source. */
  deployment_variable: string
}

/** loaded: trusted by this control plane and still in the folder; added_since_start:
 * in the folder, trusted after a restart; removed_since_start: still trusted, its
 * file gone or changed, trusted until a restart. */
export type TrustedCertificateAuthorityState =
  | 'loaded'
  | 'added_since_start'
  | 'removed_since_start'

/** Mirrors the control plane's `TrustedCertificateAuthorityView`. */
export interface TrustedCertificateAuthorityView {
  /** The name of the file in /etc/onprem-ai/trusted-certificate-authorities/ that holds this
   * certificate. */
  file_name: string
  /** 1-based; a file may hold several certificates. */
  position_in_file: number
  /** RFC 4514. */
  subject: string
  /** Lowercase hex. */
  sha256_fingerprint: string
  not_valid_after: string
  expired: boolean
  /** basicConstraints CA=true; a leaf certificate is shown with false. */
  is_certificate_authority: boolean
  state: TrustedCertificateAuthorityState
}

/** Mirrors the control plane's `UnusableTrustedFileView`. */
export interface UnusableTrustedFileView {
  file_name: string
  /** Why the file cannot be used, in the operator's words. */
  reason: string
  /** The error report the start wrote for this file; null for a problem that
   * appeared after the start, which the next start reports. */
  error_report_id: string | null
}

/** Mirrors the control plane's `TrustedCertificateAuthoritiesView`. */
export interface TrustedCertificateAuthoritiesView {
  /** The control-plane backend instance that answered; the loaded set is per
   * process. */
  cp_backend_instance_id: string
  /** False means a mount problem, not an empty folder. */
  folder_present: boolean
  /** When that instance loaded its trust: its start. */
  loaded_at: string
  /** One entry per certificate, not per file: every certificate in the folder now
   * and/or loaded, each file's entries together. */
  certificate_authorities: TrustedCertificateAuthorityView[]
  unusable_files: UnusableTrustedFileView[]
  /** The certificates in the folder differ from the ones loaded; sudo
   * onprem-ai-ctl restart applies them. */
  restart_required: boolean
}

/** Mirrors the control plane's `CertificatesView`. */
export interface CertificatesView {
  /** DNS names and IP addresses an administrator added to the certificates this
   * control plane issues; empty when none. */
  additional_certificate_names: string[]
  root: RootCertificateInfo
  /** The lowest TLS version each of the edge's two ports accepts, in page order. */
  minimum_tls_versions: PortMinimumTlsVersion[]
  public_certificates: PublicCertificateView[]
  issued_certificates: IssuedCertificateView[]
  rotation: RotationProgressView
  /** The operator's own certificate authorities (/etc/onprem-ai/trusted-certificate-authorities/),
   * read-only: what this control plane loaded at start and what the folder holds
   * now. */
  trusted_certificate_authorities: TrustedCertificateAuthoritiesView
}

export interface RotateRootResponse {
  root: RootCertificateInfo
  certificate_pem: string
}

export interface PublicCertificateChangeResponse {
  public_certificate: PublicCertificateView
  message: string
}

/** includeRevoked: every certificate ever stored (revoked and expired too, newest
 * first) instead of the ones presented now. */
export async function getCertificates(includeRevoked = false): Promise<CertificatesView> {
  const params = includeRevoked ? { include_revoked: true } : undefined
  return (await axios.get<CertificatesView>(CERTIFICATES_LIST_PATH, { params })).data
}

/** The root CA's public certificate as PEM text, for a client that takes it pasted
 * (a Grafana data source's CA field) rather than as a file. */
export async function getRootCertificatePem(): Promise<string> {
  return (await axios.get<string>(ROOT_CERTIFICATE_PATH, { responseType: 'text' })).data
}

export async function rotateRootCertificate(password: string | null): Promise<RotateRootResponse> {
  return (await axios.post<RotateRootResponse>(ROTATE_ROOT_PATH, { password })).data
}

export async function uploadCertificate(body: {
  endpoint: Surface
  certificate_chain_pem: string
  private_key_pem: string
  password: string | null
}): Promise<PublicCertificateChangeResponse> {
  return (await axios.post<PublicCertificateChangeResponse>(UPLOAD_PATH, body)).data
}

export async function setCertificateSource(body: {
  endpoint: Surface
  certificate_source: CertificateSource
  password: string | null
}): Promise<PublicCertificateChangeResponse> {
  return (await axios.post<PublicCertificateChangeResponse>(SET_SOURCE_PATH, body)).data
}

export interface AdditionalCertificateNamesResponse {
  additional_certificate_names: string[]
  message: string
}

/** Sends the list as the operator typed it; the control plane validates, normalizes and
 * deduplicates it, and refuses with the reason. */
export async function setAdditionalCertificateNames(
  additionalCertificateNames: string[],
): Promise<AdditionalCertificateNamesResponse> {
  return (
    await axios.post<AdditionalCertificateNamesResponse>(SET_ADDITIONAL_NAMES_PATH, {
      additional_certificate_names: additionalCertificateNames,
    })
  ).data
}

export interface MinimumTlsVersionResponse {
  minimum_tls_versions: PortMinimumTlsVersion[]
  message: string
}

/** Sets one port's lowest TLS version; null returns to the default. The control plane
 * refuses with the reason when the deployment sets it. */
export async function setMinimumTlsVersion(
  port: EdgePort,
  minimumTlsVersion: MinimumTlsVersion | null,
): Promise<MinimumTlsVersionResponse> {
  return (
    await axios.post<MinimumTlsVersionResponse>(SET_MINIMUM_TLS_VERSION_PATH, {
      port,
      minimum_tls_version: minimumTlsVersion,
    })
  ).data
}
