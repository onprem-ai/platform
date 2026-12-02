import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import RecoveryPage from '@/pages/RecoveryPage.vue'

const replace = vi.fn()
const checkRecoveryLink = vi.fn()
const recoverySetPassword = vi.fn()
const recoverySignIn = vi.fn()

vi.mock('vue-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-router')>()),
  useRouter: () => ({ replace }),
}))
vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ checkRecoveryLink, recoverySetPassword, recoverySignIn }),
}))

beforeEach(() => {
  for (const mock of [replace, checkRecoveryLink, recoverySetPassword, recoverySignIn]) mock.mockReset()
})

afterEach(() => {
  globalThis.history.replaceState(null, '', '/')
  document.body.innerHTML = ''
})

async function open(fragment: string) {
  globalThis.history.replaceState(null, '', `/recovery${fragment}`)
  const wrapper = mount(RecoveryPage, { attachTo: document.body })
  await flushPromises()
  return wrapper
}

describe('RecoveryPage', () => {
  it('shows a spinner while it reads what the link does, and removes the token from the address bar', async () => {
    checkRecoveryLink.mockReturnValue(new Promise(() => {}))
    globalThis.history.replaceState(null, '', '/recovery#token=___probe___-token')
    const wrapper = mount(RecoveryPage, { attachTo: document.body })
    expect(wrapper.find('[data-testid="recovery-checking"]').exists()).toBe(true)
    expect(globalThis.location.hash).toBe('')
    expect(checkRecoveryLink).toHaveBeenCalledWith('___probe___-token')
    wrapper.unmount()
  })

  it('sets a new password for a local account and then sends the person to sign in', async () => {
    checkRecoveryLink.mockResolvedValue({ username: 'admin', recovery_action: 'set-password' })
    recoverySetPassword.mockResolvedValue(undefined)
    const wrapper = await open('#token=___probe___-token')
    expect(wrapper.text()).toContain('Set a new password')
    expect(wrapper.text()).toContain('admin')
    await wrapper.find('[data-testid="recovery-new-password"]').setValue('___probe___-new-password')
    await wrapper.find('[data-testid="recovery-confirm-password"]').setValue('___probe___-new-password')
    await wrapper.find('[data-testid="recovery-set-password"]').trigger('submit')
    await flushPromises()
    expect(recoverySetPassword).toHaveBeenCalledWith('___probe___-token', '___probe___-new-password')
    expect(recoverySignIn).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="recovery-password-set"]').exists()).toBe(true)
    await wrapper.find('[data-testid="recovery-go-to-sign-in"]').trigger('click')
    expect(replace).toHaveBeenCalledWith('/login')
    wrapper.unmount()
  })

  it('refuses two different passwords before asking the control plane', async () => {
    checkRecoveryLink.mockResolvedValue({ username: 'admin', recovery_action: 'set-password' })
    const wrapper = await open('#token=___probe___-token')
    await wrapper.find('[data-testid="recovery-new-password"]').setValue('___probe___-new-password')
    await wrapper.find('[data-testid="recovery-confirm-password"]').setValue('___probe___-other-password')
    await wrapper.find('[data-testid="recovery-set-password"]').trigger('submit')
    await flushPromises()
    expect(recoverySetPassword).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="recovery-error"]').text()).toContain('not the same')
    wrapper.unmount()
  })

  it('shows the control plane reason when setting the password is refused', async () => {
    checkRecoveryLink.mockResolvedValue({ username: 'admin', recovery_action: 'set-password' })
    recoverySetPassword.mockRejectedValue({
      isAxiosError: true,
      response: { data: { detail: '___probe___ already used' } },
    })
    const wrapper = await open('#token=___probe___-token')
    await wrapper.find('[data-testid="recovery-new-password"]').setValue('___probe___-new-password')
    await wrapper.find('[data-testid="recovery-confirm-password"]').setValue('___probe___-new-password')
    await wrapper.find('[data-testid="recovery-set-password"]').trigger('submit')
    await flushPromises()
    expect(wrapper.find('[data-testid="recovery-error"]').text()).toContain('___probe___ already used')
    wrapper.unmount()
  })

  it('signs in once where a password cannot help', async () => {
    checkRecoveryLink.mockResolvedValue({ username: 'sso-admin', recovery_action: 'sign-in' })
    recoverySignIn.mockResolvedValue(undefined)
    const wrapper = await open('#token=___probe___-token')
    expect(wrapper.find('[data-testid="recovery-set-password"]').exists()).toBe(false)
    await wrapper.find('[data-testid="recovery-sign-in-submit"]').trigger('click')
    await flushPromises()
    expect(recoverySignIn).toHaveBeenCalledWith('___probe___-token')
    expect(replace).toHaveBeenCalledWith('/home')
    wrapper.unmount()
  })

  it('shows the control plane reason when the link cannot be used', async () => {
    checkRecoveryLink.mockRejectedValue({
      isAxiosError: true,
      response: { data: { detail: '___probe___ expired' } },
    })
    const wrapper = await open('#token=___probe___-used')
    expect(wrapper.find('[data-testid="recovery-error"]').text()).toContain('___probe___ expired')
    wrapper.unmount()
  })

  it('says what is missing when the link has no token', async () => {
    const wrapper = await open('')
    expect(checkRecoveryLink).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('#token=')
    wrapper.unmount()
  })
})
