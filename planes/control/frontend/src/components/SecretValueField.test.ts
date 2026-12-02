import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import SecretValueField from '@/components/SecretValueField.vue'
import { copyToClipboard } from '@/utils/clipboard'

vi.mock('@/utils/clipboard', () => ({ copyToClipboard: vi.fn() }))

const SECRET = 'onprem-gw-___probe___secret'

let wrapper: VueWrapper | null = null

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  vi.mocked(copyToClipboard).mockReset()
})

function mountField(value = SECRET) {
  wrapper = mount(SecretValueField, {
    props: { value, label: 'API gateway key', testId: 'secret' },
  })
  return wrapper
}

describe('SecretValueField', () => {
  it('starts masked, one mask character per character of the value', () => {
    const field = mountField()
    const shown = field.get('[data-testid="secret"]')
    expect(shown.text()).not.toContain(SECRET)
    expect(shown.text()).toBe('\u2022'.repeat(SECRET.length))
    expect(shown.attributes('data-visible')).toBe('false')
  })

  it('copies the value while it stays masked', async () => {
    const field = mountField()
    await field.get('[data-testid="secret-copy"]').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith(SECRET, 'API gateway key copied')
    expect(field.get('[data-testid="secret"]').text()).not.toContain(SECRET)
  })

  it('shows and hides the value on the toggle', async () => {
    const field = mountField()
    const toggle = field.get('[data-testid="secret-toggle"]')
    expect(toggle.attributes('title')).toBe('Show API gateway key')
    await toggle.trigger('click')
    expect(field.get('[data-testid="secret"]').text()).toBe(SECRET)
    expect(toggle.attributes('title')).toBe('Hide API gateway key')
    await toggle.trigger('click')
    expect(field.get('[data-testid="secret"]').text()).not.toContain(SECRET)
  })

  it('masks again when a different value arrives', async () => {
    const field = mountField()
    await field.get('[data-testid="secret-toggle"]').trigger('click')
    await field.setProps({ value: 'onprem-gw-___probe___other' })
    expect(field.get('[data-testid="secret"]').text()).not.toContain('___probe___other')
  })
})
