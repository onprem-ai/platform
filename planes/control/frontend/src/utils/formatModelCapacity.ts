/** Format model capacity tokens exactly as shown on the Status and APIs pages. */
export function formatModelCapacityTokens(tokens: number | null | undefined): string {
  if (tokens === null || tokens === undefined) return 'unknown'
  if (tokens >= 1_000_000) return `${(tokens / 1_000_000).toFixed(1)}M`
  if (tokens >= 1_000) return `${(tokens / 1_000).toFixed(1)}k`
  return tokens.toLocaleString()
}
