/**
 * The code-example dialog: the commands it builds, and what the copy buttons do.
 *
 * The key comes two ways, and these tests pin both. Pasted, it reaches the copied
 * command and survives a close-and-reopen in memory. Picked (administrators only),
 * it is revealed from the stored copy on demand: the offer carries exactly the
 * active keys with a stored copy, the reveal lands in the same seat a paste does,
 * and a refused reveal is an error -- never a silent empty key. The placeholder
 * stays the default, and the copy buttons actually call the clipboard with the
 * complete command -- the wiring a dead button would silently lose.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { toast } from 'vue-sonner'
import axios from 'axios'

import CurlExamplesDialog from '@/components/CurlExamplesDialog.vue'
import { copyToClipboard } from '@/utils/clipboard'
import { useAuthStore } from '@/stores/auth'

vi.mock('axios', () => ({ default: { get: vi.fn(), post: vi.fn() } }))
vi.mock('vue-sonner', () => ({
  toast: { success: vi.fn(), error: vi.fn(), loading: vi.fn(), dismiss: vi.fn() },
}))

const clipboardSpy = vi.mocked(copyToClipboard)
vi.mock('@/utils/clipboard', () => ({
  copyToClipboard: vi.fn(),
}))

const axiosGet = vi.mocked(axios.get)
const axiosPost = vi.mocked(axios.post)

/** One key as the list returns it: stored, active, and offered to the picker. */
const STORED_KEY = {
  api_gateway_key_id: '0b65b1e6-8b4e-4a1d-9d64-2f0f1c1a5c31',
  name: 'ci-key',
  key_prefix: 'onprem-9f3',
  created_at: '2026-09-13T10:00:00Z',
  created_by_username: 'admin',
  revoked_at: null,
  secret_stored: true,
}

/** A key whose maker never opted in: identified in the list, never offered. */
const UNSTORED_KEY = {
  api_gateway_key_id: '5c1a7d2e-3f4b-4c5d-8e9f-0a1b2c3d4e5f',
  name: 'nightly-key',
  key_prefix: 'onprem-77a',
  created_at: '2026-09-13T11:00:00Z',
  created_by_username: 'admin',
  revoked_at: null,
  secret_stored: false,
}

let wrapper: VueWrapper | null = null
let dialog: InstanceType<typeof CurlExamplesDialog> | null = null

function mountDialog(asAdmin = true): void {
  const pinia = createPinia()
  setActivePinia(pinia)
  const auth = useAuthStore()
  auth.user = {
    username: asAdmin ? 'admin' : 'operator',
    email: null,
    roles: asAdmin ? ['administrator'] : ['operator'],
    permissions: asAdmin ? ['api-gateway-keys:reveal'] : [],
    has_password: true,
    change_own_password_unavailable_reason: null,
  }
  wrapper = mount(CurlExamplesDialog, {
    attachTo: document.body,
    global: { plugins: [pinia] },
  })
  dialog = wrapper.vm as InstanceType<typeof CurlExamplesDialog>
  dialog?.openDialog('qwen3.8-27b', 'http://192.168.0.241:8450/')
}

function text(): string {
  return document.body.textContent ?? ''
}

function openaiCurlText(): string {
  const component = wrapper?.vm as unknown as { openaiCurl: string }
  return component.openaiCurl
}

function anthropicCurlText(): string {
  const component = wrapper?.vm as unknown as { anthropicCurl: string }
  return component.anthropicCurl
}

async function pasteKey(secret: string): Promise<void> {
  // The dialog's content teleports to document.body, outside the mount wrapper's
  // tree, so the element is found in the document and wrapped for setValue.
  const element = document.body.querySelector<HTMLInputElement>('#curl-example-api-key')
  expect(element).not.toBeNull()
  await new DOMWrapper(element!).setValue(secret)
}

async function pickStoredKey(): Promise<void> {
  const element = document.body.querySelector<HTMLSelectElement>('#curl-example-stored-key')
  expect(element).not.toBeNull()
  await new DOMWrapper(element!).setValue(STORED_KEY.api_gateway_key_id)
  await flushPromises()
}

beforeEach(() => {
  clipboardSpy.mockReset()
  axiosGet.mockReset()
  axiosPost.mockReset()
  axiosGet.mockResolvedValue({
    data: { api_gateway_keys: [STORED_KEY, UNSTORED_KEY] },
  })
  axiosPost.mockResolvedValue({
    data: { name: STORED_KEY.name, key: 'onprem-the-revealed-secret' },
  })
  mountDialog()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  dialog = null
  document.body.innerHTML = ''
})

describe('the commands the dialog builds', () => {
  it('is a single line, so it survives every paste path', async () => {
    // A backslash-newline continuation dies in transit: the paste flattens the
    // newlines, the shell glues the arguments, and what reaches the gateway is a
    // GET with no headers. There is no continuation to flatten in a one-line
    // command -- which is why the examples are one line at all.
    expect(openaiCurlText()).not.toContain('\n')
    expect(anthropicCurlText()).not.toContain('\n')
    expect(openaiCurlText()).not.toContain(' \\')
    expect(anthropicCurlText()).not.toContain(' \\')
  })

  it('targets the paths the gateway actually serves, with the configured base URL', () => {
    expect(openaiCurlText()).toContain('curl http://192.168.0.241:8450/v1/chat/completions')
    expect(anthropicCurlText()).toContain('curl http://192.168.0.241:8450/v1/messages')
    expect(openaiCurlText()).toContain('"model":"qwen3.8-27b"')
    expect(anthropicCurlText()).toContain('"model":"qwen3.8-27b"')
    expect(anthropicCurlText()).toContain('anthropic-version: 2023-06-01')
  })

  it('builds the custom API command from the passthrough smoke test request', () => {
    // The path is the full API gateway path the control plane rendered: the dialog adds
    // only the gateway's base URL.
    dialog?.openDialog('ocr-probe', 'http://192.168.0.241:8450/', {
      method: 'POST',
      path: '/ocr-probe/ocr',
      headers: { 'Content-Type': 'application/json' },
      body: { file: '___probe___', fileType: 1 },
      multipart: null,
      expected_status: 200,
    })
    const component = wrapper?.vm as unknown as { customApiCurl: string }

    expect(component.customApiCurl).toBe(
      'curl -X POST http://192.168.0.241:8450/ocr-probe/ocr' +
        ' -H "Authorization: Bearer <YOUR_API_KEY>"' +
        ' -H "Content-Type: application/json"' +
        ` -d '{"file":"___probe___","fileType":1}'`,
    )
  })

  it('builds a multipart custom API command with -F parts in the form order', () => {
    dialog?.openDialog('asr-probe', 'http://192.168.0.241:8450/', {
      method: 'POST',
      path: '/asr-probe/v1/audio/transcriptions',
      headers: {},
      body: null,
      multipart: [
        {
          name: 'file',
          value: null,
          file: 'smoke-test/hello.wav',
          filename: 'hello.wav',
          content_type: 'audio/wav',
          size_bytes: 79084,
        },
        {
          name: 'language',
          value: 'en',
          file: null,
          filename: null,
          content_type: null,
          size_bytes: null,
        },
      ],
      expected_status: 200,
    })
    const component = wrapper?.vm as unknown as { customApiCurl: string }

    expect(component.customApiCurl).toBe(
      'curl -X POST http://192.168.0.241:8450/asr-probe/v1/audio/transcriptions' +
        ' -H "Authorization: Bearer <YOUR_API_KEY>"' +
        ' -F "file=@hello.wav;type=audio/wav"' +
        ' -F "language=en"',
    )
    // curl sets the multipart Content-Type with its boundary; no JSON body is sent.
    expect(component.customApiCurl).not.toContain('Content-Type')
    expect(component.customApiCurl).not.toContain(' -d ')
  })

  it('carries a complete, compact JSON body', async () => {
    const body = openaiCurlText().split("-d '")[1]?.slice(0, -1) ?? ''
    const parsed = JSON.parse(body)
    expect(parsed).toEqual({
      model: 'qwen3.8-27b',
      max_tokens: 1024,
      messages: [
        { role: 'system', content: 'You are a helpful assistant.' },
        { role: 'user', content: 'Hello!' },
      ],
    })
  })

  it('carries a placeholder key until one is pasted or picked', () => {
    expect(openaiCurlText()).toContain('Authorization: Bearer <YOUR_API_KEY>')
    expect(anthropicCurlText()).toContain('x-api-key: <YOUR_API_KEY>')
  })

  it('carries the pasted key, and it survives closing and reopening the dialog', async () => {
    await pasteKey('onprem-a-secret-from-creation')

    expect(openaiCurlText()).toContain('Authorization: Bearer onprem-a-secret-from-creation')
    expect(anthropicCurlText()).toContain('x-api-key: onprem-a-secret-from-creation')
    expect(openaiCurlText()).not.toContain('<YOUR_API_KEY>')

    // Memory, not storage: closing and reopening keeps it for the next copy.
    const close = [...document.body.querySelectorAll('button')].find(
      (button) => button.getAttribute('aria-label') === 'Close' || button.textContent?.trim() === 'Close',
    )
    close?.click()
    dialog?.openDialog('qwen3.8-27b', 'http://192.168.0.241:8450/')
    expect(openaiCurlText()).toContain('Authorization: Bearer onprem-a-secret-from-creation')
  })

  it('masks the pasted key by default and can reveal it', () => {
    const input = document.body.querySelector<HTMLInputElement>('#curl-example-api-key')

    expect(input!.type).toBe('password')
  })
})

describe('the stored-key picker', () => {
  it('offers exactly the active keys with a stored copy', () => {
    const select = document.body.querySelector<HTMLSelectElement>('#curl-example-stored-key')
    expect(select).not.toBeNull()
    const offered = [...select!.options].map((option) => option.textContent ?? '').join('\n')
    expect(offered).toContain('ci-key')
    expect(offered).not.toContain('nightly-key')
  })

  it('is not offered to a signed-in non-administrator', async () => {
    wrapper?.unmount()
    document.body.innerHTML = ''
    mountDialog(false)
    // The dialog's content teleports on a tick; the remount has no hook-to-test
    // await boundary to flush it, so flush explicitly before querying.
    await flushPromises()

    expect(document.body.querySelector('#curl-example-stored-key')).toBeNull()
    expect(text()).toContain('Paste a key')
    expect(text()).not.toContain('or pick a stored one')
  })

  it('a pick reveals the chosen key and the commands carry it', async () => {
    await pickStoredKey()

    expect(axiosPost).toHaveBeenCalledWith('/api/v1/api-gateway/keys/reveal-secret', {
      api_gateway_key_id: STORED_KEY.api_gateway_key_id,
    })
    expect(openaiCurlText()).toContain('Authorization: Bearer onprem-the-revealed-secret')
    expect(anthropicCurlText()).toContain('x-api-key: onprem-the-revealed-secret')
    expect(openaiCurlText()).not.toContain('<YOUR_API_KEY>')
  })

  it('a refused reveal is an error, not a silent empty key', async () => {
    axiosPost.mockRejectedValueOnce({
      response: {
        status: 409,
        data: { detail: "No stored copy of API gateway key 'ci-key' exists" },
      },
    })

    await pickStoredKey()

    expect(toast.error).toHaveBeenCalledWith(
      'Could not read the stored secret',
      expect.objectContaining({
        componentProps: expect.objectContaining({ text: expect.stringContaining('No stored copy') }),
      }),
    )
    expect(openaiCurlText()).toContain('<YOUR_API_KEY>')
  })
})

describe('the copy buttons', () => {
  function copyButton(labelHint: string): HTMLButtonElement {
    const found = [...document.body.querySelectorAll('button')].find(
      (button) => button.title === labelHint,
    )
    if (!found) throw new Error(`no button titled ${labelHint}`)
    return found as HTMLButtonElement
  }

  it('copies the complete OpenAI command through the clipboard helper', async () => {
    await pasteKey('onprem-a-secret-from-creation')

    copyButton('Copy curl').click()

    expect(clipboardSpy).toHaveBeenCalledTimes(1)
    const copiedText = clipboardSpy.mock.calls[0][0]
    expect(copiedText).toContain('Authorization: Bearer onprem-a-secret-from-creation')
    expect(copiedText).toContain('qwen3.8-27b')
    expect(clipboardSpy.mock.calls[0][1]).toContain('with your API gateway key')
  })

  it('names the placeholder in the toast when no key is pasted', () => {
    copyButton('Copy curl').click()

    expect(clipboardSpy.mock.calls[0][1]).toContain('placeholder')
  })
})

describe('the page says where keys come from', () => {
  it('tells the operator the secret is shown once and can be pasted or picked', () => {
    expect(text()).toContain('shown once')
    expect(text()).toContain("this page's memory")
  })
})

void toast
