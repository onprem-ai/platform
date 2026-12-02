/**
 * Fetch a same-origin asset URL and wrap the bytes in a File object, so
 * downstream code (size limits, FileReader base64 / data-URI conversion,
 * multipart upload) treats a picked sample asset exactly like a file coming
 * from an <input type="file">. Throws on any non-2xx response -- callers
 * must surface the error, never swallow it.
 */
export async function fetchUrlAsFile(
  url: string,
  fileName: string,
  mimeType: string,
): Promise<File> {
  const response = await fetch(url)
  if (!response.ok) {
    throw new Error(`Failed to fetch sample "${url}": HTTP ${response.status}`)
  }
  const assetBlob = await response.blob()
  return new File([assetBlob], fileName, { type: mimeType })
}
