// @vitest-environment node
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { safeRedirect } from '../../src/components/auth/auth'

const origin = 'https://images.example.com'

describe('safeRedirect', () => {
  beforeEach(() => { vi.stubGlobal('window', { location: { origin } }) })

  it('resolves same-origin paths to absolute addresses', () => {
    expect(safeRedirect('/gallery')).toBe(`${origin}/gallery`)
    expect(safeRedirect('/settings?tab=1')).toBe(`${origin}/settings?tab=1`)
    expect(safeRedirect('/')).toBe(`${origin}/`)
    expect(safeRedirect('/gallery?q=hello#top')).toBe(`${origin}/gallery?q=hello#top`)
  })

  it('keeps encoded and normalized slashes on this origin', () => {
    for (const input of ['/%09/evil.com', '/%2f/evil.com', '/%5c/evil.com', '/.//evil.com', '/a/..//evil.com']) {
      expect(new URL(safeRedirect(input)).origin, `safeRedirect(${JSON.stringify(input)}) left this origin`).toBe(origin)
    }
  })

  it('rejects addresses on other origins and the sign-in pages', () => {
    const unsafeInputs: unknown[] = [
      '//evil.com',
      '/\\evil.com',
      '/\t/evil.com',
      '/\r\n/evil.com',
      'https://evil.com',
      'javascript:alert(1)',
      '',
      '   ',
      null,
      undefined,
      '/login',
      '/login?redirect=/gallery',
      '/register',
    ]

    for (const input of unsafeInputs) {
      expect(safeRedirect(input), `expected safeRedirect(${JSON.stringify(input)}) to return '/'`).toBe('/')
    }
  })
})
