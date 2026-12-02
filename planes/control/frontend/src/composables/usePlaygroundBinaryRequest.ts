/**
 * Binary playground request transport for media-producing passthrough APIs.
 *
 * Calls an explicit public AI Gateway URL with an explicit gateway key.
 * Successful bodies remain Blob objects and are exposed through a
 * lifecycle-managed object URL.
 */
import { onBeforeUnmount, ref, type Ref } from 'vue'
import { extractPlaygroundApiError, fetchFromApiGateway } from '@/composables/usePlaygroundChat'
import type { PlaygroundPassthroughRunState } from '@/composables/usePlaygroundPassthroughRequest'

export interface PlaygroundBinaryResponseMetadata {
  contentType: string
  contentLengthBytes: number
  generationTimeSeconds: number | null
  seed: number | null
}

function idleRunState(): PlaygroundPassthroughRunState {
  return { isRunning: false, cancelled: false, elapsedMs: 0 }
}

function parseNumericHeader(value: string | null): number | null {
  if (value === null || value.trim() === '') return null
  const parsed = Number(value)
  return Number.isFinite(parsed) ? parsed : null
}

export function usePlaygroundBinaryRequest() {
  const mediaUrl: Ref<string | null> = ref(null)
  const responseBlob: Ref<Blob | null> = ref(null)
  const responseMetadata: Ref<PlaygroundBinaryResponseMetadata | null> = ref(null)
  const runState: Ref<PlaygroundPassthroughRunState> = ref(idleRunState())
  const isRunning = ref(false)
  const errorMessage: Ref<string | null> = ref(null)

  let abortController: AbortController | null = null
  let elapsedTicker: ReturnType<typeof setInterval> | null = null

  function revokeMediaUrl(): void {
    if (mediaUrl.value !== null) URL.revokeObjectURL(mediaUrl.value)
    mediaUrl.value = null
    responseBlob.value = null
    responseMetadata.value = null
  }

  function stopElapsedTicker(): void {
    if (elapsedTicker !== null) {
      clearInterval(elapsedTicker)
      elapsedTicker = null
    }
  }

  async function postPassthroughBinary(
    requestUrl: string,
    apiKey: string,
    payload: Record<string, unknown>,
    requiredContentType: string,
  ): Promise<void> {
    if (isRunning.value) return

    revokeMediaUrl()
    errorMessage.value = null
    const startedAtMs = Date.now()
    isRunning.value = true
    runState.value = { isRunning: true, cancelled: false, elapsedMs: 0 }
    elapsedTicker = setInterval(() => {
      runState.value = { ...runState.value, elapsedMs: Date.now() - startedAtMs }
    }, 200)

    abortController = new AbortController()
    try {
      const response = await fetchFromApiGateway(requestUrl, {
        method: 'POST',
        headers: {
          Authorization: `Bearer ${apiKey}`,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify(payload),
        signal: abortController.signal,
      })
      if (!response.ok) {
        const rawBody = await response.text()
        throw new Error(extractPlaygroundApiError(response.status, rawBody))
      }

      const contentType = response.headers.get('content-type')?.split(';', 1)[0] ?? ''
      if (contentType !== requiredContentType) {
        throw new Error(
          `Expected ${requiredContentType} from ${requestUrl}, received ${contentType || 'no content type'}`,
        )
      }

      const blob = await response.blob()
      responseBlob.value = blob
      mediaUrl.value = URL.createObjectURL(blob)
      responseMetadata.value = {
        contentType,
        contentLengthBytes: blob.size,
        generationTimeSeconds: parseNumericHeader(response.headers.get('x-generation-time')),
        seed: parseNumericHeader(response.headers.get('x-seed')),
      }
    } catch (err: unknown) {
      if (err instanceof Error && err.name === 'AbortError') {
        runState.value = { ...runState.value, cancelled: true }
      } else {
        errorMessage.value = err instanceof Error ? err.message : String(err)
      }
    } finally {
      stopElapsedTicker()
      isRunning.value = false
      runState.value = {
        ...runState.value,
        isRunning: false,
        elapsedMs: Date.now() - startedAtMs,
      }
      abortController = null
    }
  }

  function cancelRequest(): void {
    abortController?.abort()
  }

  onBeforeUnmount(revokeMediaUrl)

  return {
    mediaUrl,
    responseBlob,
    responseMetadata,
    runState,
    isRunning,
    errorMessage,
    postPassthroughBinary,
    cancelRequest,
    revokeMediaUrl,
  }
}
