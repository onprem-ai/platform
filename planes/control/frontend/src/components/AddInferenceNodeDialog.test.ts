import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { toast } from 'vue-sonner'
import AddInferenceNodeDialog from '@/components/AddInferenceNodeDialog.vue'

// The dialog content renders into a portal on document.body, so these tests read the
// live document rather than the wrapper's tree -- the same approach as the other
// dialog specs here. CodeMirror needs layout APIs happy-dom does not provide, and the
// editor is not what is under test: the command text and the clipboard are.
const stubs = {
  CodeBlock: {
    props: { value: String, lineNumbers: { type: Boolean, default: true } },
    template: '<pre>{{ value }}</pre>',
  },
  // The app's TooltipProvider lives in App.vue, outside this component.
  Tooltip: { template: '<span><slot /></span>' },
  TooltipTrigger: { template: '<span><slot /></span>' },
  TooltipContent: { template: '<span data-testid="tooltip-content"><slot /></span>' },
}

vi.mock('vue-sonner', () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}))

vi.mock('@/utils/inferenceNodeCommands', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/utils/inferenceNodeCommands')>()),
  createInferenceNodeJoinToken: vi.fn(),
}))
import {
  createInferenceNodeJoinToken,
  type InferenceNodeJoinToken,
} from '@/utils/inferenceNodeCommands'

const NOW = new Date('2026-10-02T14:17:00')

function joinToken(token: string, expiresAt: Date): InferenceNodeJoinToken {
  return {
    join_token: token,
    expires_at: expiresAt.toISOString(),
    ca_sha256: 'ab'.repeat(32),
    management_addresses: [
      {
        control_plane_node_id: '00000000-0000-4000-8000-000000000001',
        hostname: 'cp-1',
        management_address: '192.168.0.240',
        address_source: 'machine-lan-address',
      },
    ],
    install_command:
      'curl -fsSL https://get.onprem.ai/node/v5.10.9 | sh -s -- '
      + '--release 5.10.9 --control-plane-addresses 192.168.0.240 '
      + `--control-plane-root-certificate-sha256 ${'ab'.repeat(32)} --join-token ${token}`,
    install_command_with_outbound_proxy: null,
    connect_command:
      'sudo onprem-ai-node connect --control-plane-addresses 192.168.0.240 '
      + `--control-plane-root-certificate-sha256 ${'ab'.repeat(32)} --join-token ${token}`,
  }
}

const FIRST = joinToken('___probe___-first', new Date(NOW.getTime() + 15 * 60 * 1000))
const SECOND = joinToken('___probe___-second', new Date(NOW.getTime() + 30 * 60 * 1000))

function buttonNamed(label: string): HTMLButtonElement {
  const button = [...document.body.querySelectorAll('button')].find((candidate) =>
    (candidate.textContent ?? '').includes(label),
  )
  if (!button) throw new Error(`No button containing '${label}' among ${document.body.querySelectorAll('button').length} buttons.`)
  return button as HTMLButtonElement
}

function proxySwitch(): HTMLButtonElement {
  const element = document.body.querySelector('[data-testid="join-command-outbound-proxy"]')
  if (!element) throw new Error('The outbound proxy switch is not drawn.')
  return element as HTMLButtonElement
}

function mountDialog(props: { open: boolean; addBackNodeName?: string | null } = { open: true }): VueWrapper {
  return mount(AddInferenceNodeDialog, {
    props,
    attachTo: document.body,
    global: { stubs },
  })
}

// Resolved promises settle on the microtask queue; fake timers leave it alone.
const settle = async (): Promise<void> => {
  for (let attempt = 0; attempt < 5; attempt += 1) await Promise.resolve()
}

const text = (): string => document.body.textContent ?? ''

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(NOW)
  vi.mocked(createInferenceNodeJoinToken).mockReset().mockResolvedValue(FIRST)
  vi.mocked(toast.success).mockReset()
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: { writeText: vi.fn(() => Promise.resolve()) },
  })
})

afterEach(() => {
  vi.useRealTimers()
  document.body.innerHTML = ''
})

describe('the add-inference-node dialog', () => {
  it('creates a join token on open and shows the backend-assembled install command', async () => {
    mountDialog()
    await settle()

    expect(createInferenceNodeJoinToken).toHaveBeenCalledTimes(1)
    expect(text()).toContain(FIRST.install_command)
    expect(text()).toContain('Valid until 14:32')
    expect(text()).toContain('192.168.0.240')
    expect(text()).toContain('The command names the address of every control-plane machine (192.168.0.240 for cp-1)')
  })

  it('creates a new token every time it opens', async () => {
    const wrapper = mountDialog({ open: false })
    await settle()
    expect(createInferenceNodeJoinToken).not.toHaveBeenCalled()

    await wrapper.setProps({ open: true })
    await settle()
    await wrapper.setProps({ open: false })
    vi.mocked(createInferenceNodeJoinToken).mockResolvedValueOnce(SECOND)
    await wrapper.setProps({ open: true })
    await settle()

    expect(createInferenceNodeJoinToken).toHaveBeenCalledTimes(2)
    expect(text()).toContain(SECOND.install_command)
  })

  it('replaces an expired command with a note, and Generate new token makes a new one', async () => {
    mountDialog()
    await settle()
    // While the token is valid, Generate new token is drawn, disabled, with its reason.
    expect(buttonNamed('Generate new token').disabled).toBe(true)
    expect(text()).toContain('The current join token is valid until 14:32.')

    await vi.advanceTimersByTimeAsync(15 * 60 * 1000)

    expect(text()).not.toContain(FIRST.install_command)
    expect(text()).toContain('expired at 14:32')
    expect(text()).toContain('Expired at 14:32')
    // Copy stays drawn, disabled with its reason.
    const copy = buttonNamed('Copy')
    expect(copy.disabled).toBe(true)
    expect(text()).toContain('The join token in this command expired. Generate a new token first.')

    vi.mocked(createInferenceNodeJoinToken).mockResolvedValueOnce(SECOND)
    const generate = buttonNamed('Generate new token')
    expect(generate.disabled).toBe(false)
    generate.click()
    await settle()

    expect(text()).toContain(SECOND.install_command)
    expect(buttonNamed('Copy').disabled).toBe(false)
  })

  it('shows the connect command when adding a removed node back', async () => {
    mountDialog({ open: true, addBackNodeName: 'gpu-07' })
    await settle()

    expect(text()).toContain('Add back gpu-07')
    expect(text()).toContain('brings it back as the same inference node')
    expect(text()).toContain('add it as a new inference node')
    expect(text()).toContain('confirm the match')
    expect(text()).toContain(FIRST.connect_command)
    expect(text()).not.toContain(FIRST.install_command)
    // An inference node up to 3 minor releases behind can be added back, with its own option.
    expect(text()).toContain('before release 5.10.9')
    expect(text()).toContain('--control-plane-gateway-address')

    buttonNamed('Copy').click()
    await settle()
    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(FIRST.connect_command)
  })

  it('copies the install command when the operator clicks Copy', async () => {
    mountDialog()
    await settle()

    buttonNamed('Copy').click()
    await settle()

    expect(navigator.clipboard.writeText).toHaveBeenCalledWith(FIRST.install_command)
    expect(toast.success).toHaveBeenCalledWith('Install command copied', expect.anything())
  })

  it("starts with the control plane's outbound proxy, with the plain command one click away", async () => {
    const throughProxy = "export HTTPS_PROXY='http://<user>:<password>@proxy.example.test:3128'\n" + FIRST.install_command
    vi.mocked(createInferenceNodeJoinToken).mockResolvedValue({
      ...FIRST,
      install_command_with_outbound_proxy: throughProxy,
    })
    mountDialog()
    await settle()

    expect(text()).toContain(throughProxy)
    buttonNamed('Copy').click()
    await settle()
    expect(navigator.clipboard.writeText).toHaveBeenLastCalledWith(throughProxy)

    proxySwitch().click()
    await settle()
    expect(text()).not.toContain('export HTTPS_PROXY')
    buttonNamed('Copy').click()
    await settle()
    expect(navigator.clipboard.writeText).toHaveBeenLastCalledWith(FIRST.install_command)
  })

  it('draws the proxy switch disabled, with the reason, where it changes nothing', async () => {
    mountDialog()
    await settle()
    expect(proxySwitch().disabled).toBe(true)
    expect(proxySwitch().getAttribute('aria-checked')).toBe('false')
    expect(document.body.innerHTML).toContain('This control plane has no outbound proxy.')

    document.body.innerHTML = ''
    mountDialog({ open: true, addBackNodeName: 'gpu-07' })
    await settle()
    expect(proxySwitch().disabled).toBe(true)
    expect(document.body.innerHTML).toContain('keeps the outbound proxy saved on its machine')
  })

  it("shows the control plane's refusal and never assembles a command itself", async () => {
    vi.mocked(createInferenceNodeJoinToken).mockReset().mockRejectedValue(
      new Error('connection refused'),
    )
    mountDialog()
    await settle()

    expect(text()).toContain('connection refused')
    expect(text()).not.toContain('curl -fsSL')
    // Every control stays drawn: the command shows its absence, Copy is disabled with
    // its reason, and Generate new token offers a retry.
    expect(text()).toContain('No command: the control plane did not create a join token.')
    expect(text()).toContain('Valid until: N/A')
    expect(buttonNamed('Copy').disabled).toBe(true)
    expect(buttonNamed('Generate new token').disabled).toBe(false)
  })

  it('asks to close when the operator closes it', async () => {
    const wrapper = mountDialog()
    await settle()

    buttonNamed('Close').click()
    await settle()

    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
  })
})
