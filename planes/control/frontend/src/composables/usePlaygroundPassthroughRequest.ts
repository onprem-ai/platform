/**
 * Non-streaming playground request composable, shared by the passthrough-JSON
 * (OCR-style) and transcription panels.
 *
 * Calls the operator-selected public AI Gateway endpoint directly with the
 * explicitly selected bearer key. JSON and multipart response bodies share
 * one timing, cancellation, parsing, and error-visibility implementation.
 *
 * Upstream errors surface verbatim ({detail} JSON when available
 * for a refusal by the AI Gateway, otherwise the upstream body).
 * Elapsed is the only timing metric -- passthrough APIs expose no token usage.
 */
import { ref, type Ref } from 'vue'
import { extractPlaygroundApiError, fetchFromApiGateway } from '@/composables/usePlaygroundChat'

export interface PlaygroundPassthroughRunState {
  isRunning: boolean
  /** True when the run was aborted by the user. */
  cancelled: boolean
  elapsedMs: number
}

/** One field of a multipart/form-data form the playground sends. */
export type PlaygroundMultipartField =
  | { name: string; value: string }
  | { name: string; file: File }

function idleRunState(): PlaygroundPassthroughRunState {
  return { isRunning: false, cancelled: false, elapsedMs: 0 }
}

export function usePlaygroundPassthroughRequest() {
  /** Raw response body (pretty-printed when it parses as JSON). */
  const responseText = ref('')
  /** Parsed response body, null when the body is not valid JSON. */
  const responseJson: Ref<unknown> = ref(null)
  const runState: Ref<PlaygroundPassthroughRunState> = ref(idleRunState())
  const isRunning = ref(false)
  const errorMessage: Ref<string | null> = ref(null)

  let abortController: AbortController | null = null
  let elapsedTicker: ReturnType<typeof setInterval> | null = null

  function stopElapsedTicker(): void {
    if (elapsedTicker !== null) {
      clearInterval(elapsedTicker)
      elapsedTicker = null
    }
  }

  async function executeRequest(requestFactory: (signal: AbortSignal) => Promise<Response>) {
    if (isRunning.value) return

    errorMessage.value = null
    responseText.value = ''
    responseJson.value = null

    const startedAtMs = Date.now()
    isRunning.value = true
    runState.value = { isRunning: true, cancelled: false, elapsedMs: 0 }
    // Tick elapsed while the request runs, so a stalled upstream is visible.
    elapsedTicker = setInterval(() => {
      runState.value = { ...runState.value, elapsedMs: Date.now() - startedAtMs }
    }, 200)

    abortController = new AbortController()
    try {
      const response = await requestFactory(abortController.signal)
      const rawBody = await response.text()
      if (!response.ok) {
        throw new Error(extractPlaygroundApiError(response.status, rawBody))
      }
      try {
        responseJson.value = JSON.parse(rawBody)
        responseText.value = JSON.stringify(responseJson.value, null, 2)
      } catch {
        // Upstream body forwarded verbatim is not guaranteed to be JSON.
        responseJson.value = null
        responseText.value = rawBody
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

  async function postPassthroughJson(
    requestUrl: string,
    apiKey: string,
    payload: Record<string, unknown>,
  ): Promise<void> {
    await executeRequest((signal) =>
      fetchFromApiGateway(requestUrl, {
        method: 'POST',
        headers: {
          Authorization: `Bearer ${apiKey}`,
          'Content-Type': 'application/json',
        },
        body: JSON.stringify(payload),
        signal,
      }),
    )
  }

  /**
   * POST a multipart/form-data form: the fields in their order, a text field as its
   * value and a file field as the file the operator chose. The browser sets the
   * Content-Type header with the form's boundary.
   */
  async function postMultipartForm(
    requestUrl: string,
    apiKey: string,
    fields: PlaygroundMultipartField[],
  ): Promise<void> {
    const formData = new FormData()
    for (const field of fields) {
      if ('file' in field) formData.append(field.name, field.file)
      else formData.append(field.name, field.value)
    }
    await executeRequest((signal) =>
      fetchFromApiGateway(requestUrl, {
        method: 'POST',
        headers: { Authorization: `Bearer ${apiKey}` },
        body: formData,
        signal,
      }),
    )
  }

  function cancelRequest(): void {
    abortController?.abort()
  }

  return {
    responseText,
    responseJson,
    runState,
    isRunning,
    errorMessage,
    postPassthroughJson,
    postMultipartForm,
    cancelRequest,
  }
}
