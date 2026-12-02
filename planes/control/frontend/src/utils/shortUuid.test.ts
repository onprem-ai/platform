import { describe, expect, it } from 'vitest'
import { shortUuid } from '@/utils/shortUuid'

describe('shortUuid', () => {
  it('shows the random tail of a version 7 UUID, not its shared timestamp head', () => {
    // Two ids created a millisecond apart share their head; only the tail tells them apart.
    expect(shortUuid('01928f3c-5a2b-7c4d-8e9f-0a1b2c3d4e5f')).toBe('2c3d4e5f')
    expect(shortUuid('01928f3c-5a2c-7a00-9b11-ffeeddccbbaa')).toBe('ddccbbaa')
  })

  it('shows the head of any other UUID', () => {
    expect(shortUuid('3f2b8c1d-9e4a-4b6f-8a2d-1c3e5f7a9b0d')).toBe('3f2b8c1d')
  })

  it('drops a prefix such as a GPU UUID\'s', () => {
    expect(shortUuid('GPU-0695d9c8-2db6-e548-fb5f-fcb0ec7d8d0d')).toBe('0695d9c8')
  })

  it('returns a value that is not a UUID whole', () => {
    expect(shortUuid('replica-1')).toBe('replica-1')
  })
})
