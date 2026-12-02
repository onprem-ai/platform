/**
 * Configuration → Providers: the parties model weights are downloaded from, and the
 * signing policy of each (`/api/v1/settings/model-weight-providers/*`). Reading needs
 * settings:read, changing settings:write.
 */

import axios from 'axios'

export const MODEL_WEIGHT_PROVIDERS_LIST_PATH = '/api/v1/settings/model-weight-providers/list'
export const MODEL_WEIGHT_PROVIDER_UPDATE_SIGNING_POLICY_PATH =
  '/api/v1/settings/model-weight-providers/update-signing-policy'
export const MODEL_SIGNING_TRUST_PATH = '/api/v1/settings/model-weight-providers/model-signing-trust'

/** Mirrors the control plane's `ModelWeightProviderView`. */
export interface ModelWeightProviderView {
  provider: string
  label: string
  /** What the provider needs to download: the OnPrem AI license key, or nothing. */
  access: 'license-key' | 'none'
  signs_model_weights: boolean
  /** Why the signing policy does not apply; null when it does. */
  signing_unavailable_reason: string | null
  verify_signatures: boolean
  sigstore_identity: string | null
  sigstore_issuer: string | null
  model_weight_count: number
  updated_at: string
}

/** The body of `update-signing-policy`: the whole policy, as one statement. */
export interface ModelWeightProviderSigningPolicyRequest {
  provider: string
  verify_signatures: boolean
  sigstore_identity: string | null
  sigstore_issuer: string | null
}

/** Mirrors the control plane's `ModelSigningCertificateAuthority`. */
export interface ModelSigningCertificateAuthority {
  common_name: string
  organization: string | null
  valid_from: string
  valid_until: string
  sha256_fingerprint: string
}

function providersOf(data: unknown, path: string): ModelWeightProviderView[] {
  const providers = (data as Partial<Record<'model_weight_providers', unknown>> | null)?.model_weight_providers
  if (!Array.isArray(providers)) {
    throw new Error(
      `${path} returned no \`model_weight_providers\` array, so the model weight providers are unknown`,
    )
  }
  return providers as ModelWeightProviderView[]
}

/** Every model weight provider with its signing policy. */
export async function fetchModelWeightProviders(): Promise<ModelWeightProviderView[]> {
  const response = await axios.get(MODEL_WEIGHT_PROVIDERS_LIST_PATH)
  return providersOf(response.data, MODEL_WEIGHT_PROVIDERS_LIST_PATH)
}

/** Set one provider's signing policy; answers every provider as it is now. */
export async function updateModelWeightProviderSigningPolicy(
  request: ModelWeightProviderSigningPolicyRequest,
): Promise<ModelWeightProviderView[]> {
  const response = await axios.post(MODEL_WEIGHT_PROVIDER_UPDATE_SIGNING_POLICY_PATH, request)
  return providersOf(response.data, MODEL_WEIGHT_PROVIDER_UPDATE_SIGNING_POLICY_PATH)
}

/** The certificate authorities every inference node checks signatures against. */
export async function fetchModelSigningTrust(): Promise<ModelSigningCertificateAuthority[]> {
  const response = await axios.get<{ certificate_authorities?: unknown }>(MODEL_SIGNING_TRUST_PATH)
  const authorities = response.data?.certificate_authorities
  if (!Array.isArray(authorities)) {
    throw new Error(
      `${MODEL_SIGNING_TRUST_PATH} returned no \`certificate_authorities\` array, so what model ` +
        'signatures are checked against is unknown',
    )
  }
  return authorities as ModelSigningCertificateAuthority[]
}
