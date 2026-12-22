import { beforeEach, describe, expect, it, vi } from 'vitest'
import { buildLoginPathWithRedirect, redirectToLogin, takeKeptFragment } from '@/utils/authRedirect'

// The login address never carries a fragment: a fragment is what a browser never
// sends, and the redirect parameter is sent (to single sign-on as return_to). The
// fragment of the sign-in target waits in this tab's sessionStorage, for one use.

const PATH = '/mcp-access/confirm'
const FRAGMENT = '#agent-key-half-digest=abc&ticket=t.1&name=agent-a'
const STORAGE_KEY = 'onprem-ai:sign-in-target-fragment'

beforeEach(() => {
  sessionStorage.clear()
})

/** A browser that refuses sessionStorage (blocked site data): every call throws.
 * Replaces the global itself, so it holds whatever the test window's storage is made
 * of; undone after the test (unstubGlobals in vitest.config.ts). */
function stubRefusingStorage() {
  const refuse = (): never => {
    throw new Error('___probe___ storage is blocked')
  }
  const refusing = {
    getItem: vi.fn(refuse),
    setItem: vi.fn(refuse),
    removeItem: vi.fn(refuse),
    clear: vi.fn(refuse),
  }
  vi.stubGlobal('sessionStorage', refusing)
  return refusing
}

describe('buildLoginPathWithRedirect', () => {
  it('names the page to come back to', () => {
    expect(buildLoginPathWithRedirect('/servers?node=a')).toBe('/login?redirect=%2Fservers%3Fnode%3Da')
    expect(buildLoginPathWithRedirect('/')).toBe('/login')
  })

  it('keeps a fragment out of the login address and in the browser', () => {
    const login = buildLoginPathWithRedirect(PATH + FRAGMENT)

    expect(login).toBe('/login?redirect=%2Fmcp-access%2Fconfirm')
    expect(JSON.parse(sessionStorage.getItem(STORAGE_KEY)!)).toEqual({ path: PATH, fragment: FRAGMENT })
  })

  it('keeps the query of the target with the path', () => {
    expect(buildLoginPathWithRedirect(`/config/security?tab=a${FRAGMENT}`)).toBe(
      '/login?redirect=%2Fconfig%2Fsecurity%3Ftab%3Da',
    )
    expect(takeKeptFragment('/config/security?tab=a')).toBe(FRAGMENT)
  })

  it('clears an older kept fragment when the new target has none: the entry belongs to the latest target', () => {
    buildLoginPathWithRedirect(PATH + FRAGMENT)
    buildLoginPathWithRedirect('/servers')

    expect(sessionStorage.getItem(STORAGE_KEY)).toBeNull()
    expect(takeKeptFragment(PATH)).toBeNull()
  })

  it('stores nothing for a target without a fragment, or with an empty one', () => {
    buildLoginPathWithRedirect('/servers')
    expect(sessionStorage.getItem(STORAGE_KEY)).toBeNull()
    expect(buildLoginPathWithRedirect('/servers#')).toBe('/login?redirect=%2Fservers')
    expect(sessionStorage.getItem(STORAGE_KEY)).toBeNull()
  })

  it('still builds the login address, without the fragment, when the storage refuses', () => {
    vi.spyOn(console, 'warn').mockImplementation(() => undefined)
    stubRefusingStorage()

    expect(buildLoginPathWithRedirect(PATH + FRAGMENT)).toBe('/login?redirect=%2Fmcp-access%2Fconfirm')
    expect(console.warn).toHaveBeenCalled()
    // A target without a fragment clears the entry: that refusal breaks nothing either.
    expect(buildLoginPathWithRedirect('/servers')).toBe('/login?redirect=%2Fservers')
  })
})

describe('takeKeptFragment', () => {
  it('answers the kept fragment for its path, one time', () => {
    buildLoginPathWithRedirect(PATH + FRAGMENT)

    expect(takeKeptFragment(PATH)).toBe(FRAGMENT)
    expect(takeKeptFragment(PATH)).toBeNull()
    expect(sessionStorage.getItem(STORAGE_KEY)).toBeNull()
  })

  it('answers nothing for another path, and removes the entry all the same', () => {
    buildLoginPathWithRedirect(PATH + FRAGMENT)

    expect(takeKeptFragment('/servers')).toBeNull()
    expect(takeKeptFragment(PATH)).toBeNull()
  })

  it('answers nothing when nothing is kept', () => {
    expect(takeKeptFragment(PATH)).toBeNull()
  })

  it('answers nothing for an entry it cannot read, and removes it', () => {
    for (const stored of ['not json', 'null', '"text"', JSON.stringify({ path: PATH }), JSON.stringify({ path: PATH, fragment: 'no-hash' })]) {
      sessionStorage.setItem(STORAGE_KEY, stored)
      expect(takeKeptFragment(PATH), stored).toBeNull()
      expect(sessionStorage.getItem(STORAGE_KEY), stored).toBeNull()
    }
  })

  it('answers nothing, and throws nothing, when the storage refuses', () => {
    buildLoginPathWithRedirect(PATH + FRAGMENT)
    const refusing = stubRefusingStorage()

    expect(takeKeptFragment(PATH)).toBeNull()
    // The storage was asked, and its refusal is the answer "nothing kept".
    expect(refusing.getItem).toHaveBeenCalledWith(STORAGE_KEY)
  })
})

describe('redirectToLogin', () => {
  function at(pathname: string, search: string, hash: string): { href: string } {
    const location = { pathname, search, hash, href: '' }
    vi.spyOn(globalThis, 'location', 'get').mockReturnValue(location as unknown as Location)
    return location
  }

  it('goes to the login page with the page to come back to, the fragment kept in the browser', () => {
    const location = at(PATH, '', FRAGMENT)

    redirectToLogin()

    expect(location.href).toBe('/login?redirect=%2Fmcp-access%2Fconfirm')
    expect(takeKeptFragment(PATH)).toBe(FRAGMENT)
  })

  it('does nothing on the login page itself', () => {
    const location = at('/login', '?redirect=%2Fservers', '')

    redirectToLogin()

    expect(location.href).toBe('')
  })
})
