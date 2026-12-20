/**
 * Configuration → Providers: the parties model weights are downloaded from, the
 * signing policy of each, and the access token of a provider that takes one
 * (`/api/v1/settings/model-weight-providers/*`). Reading needs settings:read, changing
 * a signing policy settings:write, storing or clearing an access token
 * model-weight-provider-access-tokens:write.
 */

import axios from 'axios'

export const MODEL_WEIGHT_PROVIDERS_LIST_PATH = '/api/v1/settings/model-weight-providers/list'
export const MODEL_WEIGHT_PROVIDER_UPDATE_SIGNING_POLICY_PATH =
  '/api/v1/settings/model-weight-providers/update-signing-policy'
export const MODEL_SIGNING_TRUST_PATH = '/api/v1/settings/model-weight-providers/model-signing-trust'
export const MODEL_WEIGHT_PROVIDER_SET_ACCESS_TOKEN_PATH =
  '/api/v1/settings/model-weight-providers/set-access-token'
export const MODEL_WEIGHT_PROVIDER_CLEAR_ACCESS_TOKEN_PATH =
  '/api/v1/settings/model-weight-providers/clear-access-token'

/** Mirrors the control plane's `ModelWeightProviderView`. */
export interface ModelWeightProviderView {
  provider: string
  label: string
  /** What the provider takes to download: the OnPrem AI license key, an access token
   * stored for the provider (Hugging Face), or nothing. */
  access: 'license-key' | 'access-token' | 'none'
  /** Whether an access token is stored for the provider; null for a provider whose
   * access is not an access token. The token itself is never answered. */
  access_token_configured: boolean | null
  /** Why the provider takes no access token; null for a provider that takes one. */
  access_token_unavailable_reason: string | null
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

/** The body of `set-access-token`: the token replaces any stored one. */
export interface ModelWeightProviderSetAccessTokenRequest {
  provider: string
  access_token: string
}

/** The body of `clear-access-token`. */
export interface ModelWeightProviderClearAccessTokenRequest {
  provider: string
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

/** Store one provider's access token, replacing any stored one; answers every provider
 * as it is now. */
export async function setModelWeightProviderAccessToken(
  request: ModelWeightProviderSetAccessTokenRequest,
): Promise<ModelWeightProviderView[]> {
  const response = await axios.post(MODEL_WEIGHT_PROVIDER_SET_ACCESS_TOKEN_PATH, request)
  return providersOf(response.data, MODEL_WEIGHT_PROVIDER_SET_ACCESS_TOKEN_PATH)
}

/** Remove one provider's stored access token; answers every provider as it is now. */
export async function clearModelWeightProviderAccessToken(
  request: ModelWeightProviderClearAccessTokenRequest,
): Promise<ModelWeightProviderView[]> {
  const response = await axios.post(MODEL_WEIGHT_PROVIDER_CLEAR_ACCESS_TOKEN_PATH, request)
  return providersOf(response.data, MODEL_WEIGHT_PROVIDER_CLEAR_ACCESS_TOKEN_PATH)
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
