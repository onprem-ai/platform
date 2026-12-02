/** Download explicit text returned by an authenticated API response. */
export function downloadTextFile(
  content: string,
  fileName: string,
  mimeType: string,
): void {
  const fileBlob = new Blob([content], { type: mimeType })
  const objectUrl = URL.createObjectURL(fileBlob)
  const downloadLink = document.createElement('a')
  downloadLink.href = objectUrl
  downloadLink.download = fileName
  downloadLink.click()
  URL.revokeObjectURL(objectUrl)
}
