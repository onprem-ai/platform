/**
 * How the Certificates card and its history dialog name an issued certificate: what
 * it is for and who issued it, in the operator's words.
 */
import type { IssuedCertificateView } from '@/utils/certificateCommands'

export const CERTIFICATE_SOURCE_LABELS: Record<string, string> = {
  issued: 'Built-in',
  uploaded: 'Uploaded',
  provisioned: 'Installer files',
}

const ENDPOINT_NAMES: Record<string, string> = {
  'edge-control-plane': 'Control plane (UI, API, MCP)',
  'edge-inference-api': 'Inference port (inference API, inference nodes)',
}

export function certificateFor(certificate: IssuedCertificateView): string {
  if (certificate.certificate_kind === 'inference-node') {
    return `Inference node ${certificate.inference_node_display_name ?? certificate.inference_node_id ?? ''}`
  }
  const names = certificate.subject_alternative_names.filter((name) => !name.startsWith('urn:'))
  return `${ENDPOINT_NAMES[certificate.endpoint ?? ''] ?? certificate.endpoint}${names.length > 0 ? ` (${names.join(', ')})` : ''}`
}

export function issuedBy(certificate: IssuedCertificateView): string {
  return certificate.issued_by_root ?? CERTIFICATE_SOURCE_LABELS[certificate.source] ?? certificate.source
}
