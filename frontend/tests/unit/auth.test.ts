import assert from 'node:assert/strict'
import { after, before, describe, it } from 'node:test'
import { safeRedirect } from '../../src/components/auth/auth'

const origin = 'https://images.example.com'
const scope = globalThis as { window?: unknown }

describe('safeRedirect', () => {
  before(() => { scope.window = { location: { origin } } })
  after(() => { delete scope.window })

  it('resolves same-origin paths to absolute addresses', () => {
    assert.equal(safeRedirect('/gallery'), `${origin}/gallery`)
    assert.equal(safeRedirect('/settings?tab=1'), `${origin}/settings?tab=1`)
    assert.equal(safeRedirect('/'), `${origin}/`)
    assert.equal(safeRedirect('/gallery?q=hello#top'), `${origin}/gallery?q=hello#top`)
  })

  it('keeps encoded and normalized slashes on this origin', () => {
    for (const input of ['/%09/evil.com', '/%2f/evil.com', '/%5c/evil.com', '/.//evil.com', '/a/..//evil.com']) {
      assert.equal(new URL(safeRedirect(input)).origin, origin, `safeRedirect(${JSON.stringify(input)}) left this origin`)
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
      assert.equal(safeRedirect(input), '/', `expected safeRedirect(${JSON.stringify(input)}) to return '/'`)
    }
  })
})
