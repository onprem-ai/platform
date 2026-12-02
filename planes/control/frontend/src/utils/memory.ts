/**
 * Convert Kubernetes memory format (Ki, Mi, Gi) to human-readable format
 * @param memory - Memory string like "129467244Ki", "256Mi", "96Gi"
 * @returns Human-readable format like "123.4 Gi", "256 Mi"
 */
export function formatKubernetesMemory(memory: string | null | undefined): string {
  if (!memory) return '-'
  
  // If already in human-readable format (Mi, Gi), return as-is
  if (typeof memory === 'string' && (memory.endsWith('Mi') || memory.endsWith('Gi') || memory.endsWith('Ti'))) {
    return memory
  }
  
  // Parse Kubernetes memory format
  const match = /^(\d+)(Ki|Mi|Gi|Ti|K|M|G|T|m|k)?$/i.exec(memory)
  if (!match) return memory
  
  const value = Number.parseInt(match[1], 10)
  const unit = (match[2] || '').toLowerCase()
  
  // Convert to bytes first
  let bytes: number
  switch (unit) {
    case 'ki':
      bytes = value * 1024
      break
    case 'mi':
      bytes = value * 1024 * 1024
      break
    case 'gi':
      bytes = value * 1024 * 1024 * 1024
      break
    case 'ti':
      bytes = value * 1024 * 1024 * 1024 * 1024
      break
    case 'k':
      bytes = value * 1000
      break
    case 'm':
      bytes = value * 1000 * 1000
      break
    case 'g':
      bytes = value * 1000 * 1000 * 1000
      break
    case 't':
      bytes = value * 1000 * 1000 * 1000 * 1000
      break
    default:
      // Assume bytes
      bytes = value
  }
  
  // Convert to most appropriate unit
  if (bytes >= 1024 * 1024 * 1024 * 1024) {
    return `${(bytes / (1024 * 1024 * 1024 * 1024)).toFixed(1)} Ti`
  } else if (bytes >= 1024 * 1024 * 1024) {
    return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} Gi`
  } else if (bytes >= 1024 * 1024) {
    return `${(bytes / (1024 * 1024)).toFixed(1)} Mi`
  } else if (bytes >= 1024) {
    return `${(bytes / 1024).toFixed(1)} Ki`
  } else {
    return `${bytes} B`
  }
}

/**
 * Convert bytes to Kubernetes memory format (Gi or Mi)
 * @param bytes - Size in bytes
 * @returns Kubernetes memory format like "96Gi" or "512Mi"
 */
export function bytesToKubernetesMemory(bytes: number): string {
  if (bytes <= 0) return '0Mi'
  
  // Convert to GiB (1024^3) for values >= 1 GiB, otherwise MiB
  const gib = bytes / (1024 * 1024 * 1024)
  
  if (gib >= 1) {
    // Round up to nearest integer for GiB
    return `${Math.ceil(gib)}Gi`
  } else {
    // Round up to nearest integer for MiB
    const mib = Math.ceil(bytes / (1024 * 1024))
    return `${mib}Mi`
  }
}
