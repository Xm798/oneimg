import { mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { makeUser, ok, problem, storeUser, stubApi } from './support'

// The composables share module state across the app, so every test loads its own copy.
beforeEach(() => {
  vi.resetModules()
  localStorage.clear()
  document.head.innerHTML = ''
})

describe('useSession', () => {
  it.each([
    [makeUser({ id: 1, role: 1 }), '超级管理员'],
    [makeUser({ role: 1 }), '管理员'],
    [makeUser({ role: 3 }), '普通用户'],
  ])('names the role of the stored account', async (user, label) => {
    storeUser(user)
    const { useSession } = await import('../../src/composables/useSession')
    expect(useSession().roleLabel.value).toBe(label)
  })

  it('starts signed out when the stored account is unreadable', async () => {
    localStorage.setItem('userInfo', '{broken')
    const { useSession } = await import('../../src/composables/useSession')
    expect(useSession().user.value).toEqual({})
  })
})

describe('useLogout', () => {
  const setup = async () => {
    storeUser(makeUser())
    const { useLogout } = await import('../../src/components/shell/useLogout')
    const { confirmState, settleConfirm } = await import('../../src/components/ui/confirm')
    const { addFiles } = await import('../../src/composables/useUploadQueue')
    const page = { template: '<div />' }
    const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/', component: page }, { path: '/login', component: page }] })
    await router.push('/')
    let logout!: ReturnType<typeof useLogout>
    const wrapper = mount({ setup() { logout = useLogout(); return () => null } }, { global: { plugins: [router] } })
    return { ...logout, router, wrapper, confirmState, settleConfirm, addFiles }
  }

  it.each([
    ['the server confirms', () => new Response(null, { status: 204 })],
    ['the session had already ended', problem(401, 'invalid_session')],
  ])('clears the account and opens login when %s', async (_case, response) => {
    stubApi({ 'POST /auth/logout': response })
    const { logout, router } = await setup()
    await logout()
    expect(router.currentRoute.value.path).toBe('/login')
    expect(localStorage.getItem('userInfo')).toBeNull()
  })

  it('stays signed in when the server cannot end the session', async () => {
    stubApi({ 'POST /auth/logout': problem(503, 'unavailable') })
    const { logout, pending, router } = await setup()
    await logout()
    expect(router.currentRoute.value.path).toBe('/')
    expect(localStorage.getItem('userInfo')).not.toBeNull()
    expect(pending.value).toBe(false)
  })

  it('asks before dropping files that are waiting to upload', async () => {
    const requests = stubApi({
      'GET /upload-options': ok({ allowed_types: ['image/png'] }),
      'POST /auth/logout': () => new Response(null, { status: 204 }),
    })
    const { logout, confirmState, settleConfirm, addFiles } = await setup()
    await addFiles([new File(['a'], 'a.png', { type: 'image/png' })])

    const declined = logout()
    expect(confirmState.open).toBe(true)
    settleConfirm(false)
    await declined
    expect(requests).not.toContain('POST /auth/logout')

    const accepted = logout()
    settleConfirm(true)
    await accepted
    expect(requests).toContain('POST /auth/logout')
  })
})

describe('useSite', () => {
  const load = async () => ({
    ...await import('../../src/composables/useSite'),
    ...await import('../../src/components/ui/toast'),
  })

  it('applies the site data once for concurrent and later callers', async () => {
    const requests = stubApi({ 'GET /public/config': ok({ site: { title: 'My Images', description: ' Photos ', icon: '/icon.png' } }) })
    const { loadSiteConfig, useSite } = await load()
    await Promise.all([loadSiteConfig(), loadSiteConfig()])
    await loadSiteConfig()
    expect(requests).toEqual(['GET /public/config'])
    expect(useSite().title).toBe('My Images')
    expect(document.querySelector('meta[name="description"]')?.getAttribute('content')).toBe('Photos')
    expect(document.querySelector('link[rel="icon"]')?.getAttribute('href')).toBe('/icon.png')
  })

  it('keeps the defaults on failure, warns once and tries again', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {})
    let respond: () => Response = problem(500, 'internal')
    stubApi({ 'GET /public/config': () => respond() })
    const { loadSiteConfig, useSite, toastState } = await load()
    await loadSiteConfig()
    toastState.items = []
    await loadSiteConfig()
    expect(useSite().title).toBe('OneImg')
    expect(toastState.items).toEqual([])
    respond = ok({ site: { title: 'Back' } })
    await loadSiteConfig()
    expect(useSite().title).toBe('Back')
  })
})

describe('useTags', () => {
  const load = () => import('../../src/composables/useTags')
  const tag = (id: number) => ({ id, name: `tag${id}`, count: 1 })

  it('shares one request between callers and asks again when forced', async () => {
    const requests = stubApi({ 'GET /tags': ok([tag(1)]) })
    const { loadTags, useTags } = await load()
    await Promise.all([loadTags(), loadTags()])
    expect(requests).toHaveLength(1)
    expect(useTags().tags.value).toEqual([tag(1)])
    await loadTags(true)
    expect(requests).toHaveLength(2)
  })

  it('can load after a failure', async () => {
    let respond: () => Response = problem(500, 'internal')
    stubApi({ 'GET /tags': () => respond() })
    const { loadTags, useTags } = await load()
    await expect(loadTags()).rejects.toThrow('internal')
    expect(useTags().loaded.value).toBe(false)
    respond = ok([tag(1)])
    await loadTags()
    expect(useTags().loaded.value).toBe(true)
  })

  it('remembers the five tags used last, newest first, until they are deleted', async () => {
    stubApi({ 'DELETE /tags/6': () => new Response(null, { status: 204 }) })
    const { markTagUsed, deleteTag } = await load()
    for (const id of [1, 2, 3, 4, 5, 6, 3]) markTagUsed(id)
    await deleteTag(6)
    vi.resetModules()
    const reloaded = await load()
    expect(reloaded.useTags().recentIds.value).toEqual([3, 5, 4, 2])
  })

  it('counts characters, not UTF-16 units, in tag names', async () => {
    const { tagNameError } = await load()
    expect(tagNameError('😀'.repeat(10))).toBe('')
    expect(tagNameError('a'.repeat(11))).not.toBe('')
    expect(tagNameError('  ')).not.toBe('')
  })
})

describe('useTheme', () => {
  const load = async (systemDark = false) => {
    let notify!: (event: { matches: boolean }) => void
    vi.stubGlobal('matchMedia', () => ({ matches: systemDark, addEventListener: (_type: string, listener: typeof notify) => { notify = listener } }))
    const { useTheme } = await import('../../src/composables/useTheme')
    return { ...useTheme(), systemChanged: (matches: boolean) => notify({ matches }) }
  }
  const pageIsDark = () => document.documentElement.classList.contains('dark')

  it('follows the system until a theme is chosen, and remembers the choice', async () => {
    const theme = await load()
    expect(pageIsDark()).toBe(false)
    theme.systemChanged(true)
    await nextTick()
    expect(pageIsDark()).toBe(true)

    theme.toggleTheme()
    await nextTick()
    expect(pageIsDark()).toBe(false)
    expect(localStorage.getItem('theme-preference')).toBe('light')

    vi.resetModules()
    expect((await load(true)).isDark.value).toBe(false)
  })

  it('ignores an unknown stored theme', async () => {
    localStorage.setItem('theme-preference', 'sepia')
    expect((await load(true)).preference.value).toBe('system')
    expect(pageIsDark()).toBe(true)
  })
})

describe('useLinkFormat', () => {
  const load = async () => (await import('../../src/composables/useLinkFormat')).useLinkFormat()

  it('remembers the chosen format and falls back to the plain URL', async () => {
    localStorage.setItem('link-format', 'latex')
    const format = await load()
    expect(format.value).toBe('url')
    format.value = 'markdown'
    await nextTick()
    vi.resetModules()
    expect((await load()).value).toBe('markdown')
  })
})
