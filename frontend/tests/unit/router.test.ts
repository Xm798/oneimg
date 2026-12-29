import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { RouterView } from 'vue-router'
import { makeUser, ok, problem, storeUser, stubApi } from './support'

const siteConfig = { 'GET /public/config': ok({ site: { title: 'My Images' } }) }

// The router, the session and the API client keep module state, so every test loads its own copy.
const load = async () => {
  const { default: router } = await import('../../src/router/router')
  const { api } = await import('../../src/api/client')
  const { useSession, clearSession, setSessionUser } = await import('../../src/composables/useSession')
  const { toastState } = await import('../../src/components/ui/toast')
  return { router, api, session: useSession().user, clearSession, setSessionUser, toastState }
}

beforeEach(() => {
  vi.resetModules()
  localStorage.clear()
  window.history.replaceState(null, '', '/')
})

describe('router guard', () => {
  it('sends signed-out visitors to login with the page they asked for', async () => {
    const requests = stubApi(siteConfig)
    const { router } = await load()
    await router.push('/gallery?q=cat')
    expect(router.currentRoute.value.path).toBe('/login')
    expect(router.currentRoute.value.query.redirect).toBe('/gallery?q=cat')
    expect(document.title).toBe('登录 - My Images')
    expect(requests).not.toContain('GET /me')
  })

  it('asks for the site config and the account at the same time', async () => {
    storeUser(makeUser())
    let sendConfig!: () => void
    const requests = stubApi({
      'GET /public/config': () => new Promise(resolve => { sendConfig = () => resolve(siteConfig['GET /public/config']()) }),
      'GET /me': problem(401, 'invalid_session'),
    })
    const { router } = await load()
    const navigation = router.push('/stats')
    await vi.waitFor(() => expect([...requests].sort()).toEqual(['GET /me', 'GET /public/config']))
    // Lets the rejected account request settle before the config arrives.
    await new Promise(resolve => setTimeout(resolve))
    sendConfig()
    await navigation
    expect(router.currentRoute.value.fullPath).toBe('/login?redirect=/stats')
    expect(document.title).toBe('登录 - My Images')
  })

  it('opens the page and takes over the account data from the server', async () => {
    storeUser(makeUser({ role: 1, permission: { codes: [], bucket_ids: [] } }))
    stubApi({ ...siteConfig, 'GET /me': ok(makeUser({ role: 1, permission: { codes: ['user:list'], bucket_ids: [] } })) })
    const { router, session } = await load()
    await router.push('/users')
    expect(router.currentRoute.value.name).toBe('Users')
    expect(session.value.permission?.codes).toEqual(['user:list'])
    expect(JSON.parse(localStorage.getItem('userInfo')!).permission.codes).toEqual(['user:list'])
  })

  it.each([401, 403])('ends the session when the server answers %i for the account', async status => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': problem(status, 'invalid_session') })
    const { router, session } = await load()
    await router.push('/stats')
    expect(router.currentRoute.value.fullPath).toBe('/login?redirect=/stats')
    expect(session.value).toEqual({})
    expect(localStorage.getItem('userInfo')).toBeNull()
  })

  it('ends the session when the cookie belongs to another account', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': ok(makeUser({ id: 8, username: 'bob' })) })
    const { router } = await load()
    await router.push('/stats')
    expect(router.currentRoute.value.fullPath).toBe('/login')
    expect(localStorage.getItem('userInfo')).toBeNull()
  })

  it('keeps the local session and warns once while the server is unavailable', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': problem(503, 'unavailable') })
    const { router, session, toastState } = await load()
    await router.push('/stats')
    expect(toastState.items.map(item => item.message)).toEqual(['暂时无法确认登录状态，请稍后重试'])
    toastState.items = []
    await router.push('/account')
    expect(router.currentRoute.value.name).toBe('Account')
    expect(session.value.username).toBe('alice')
    expect(toastState.items).toEqual([])
  })

  it('still applies the stored permissions while the server is unavailable', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': problem(503, 'unavailable') })
    const { router } = await load()
    await router.push('/users')
    expect(router.currentRoute.value.path).toBe('/upload')
  })

  it('checks the account once per page, not on query changes', async () => {
    storeUser(makeUser())
    const requests = stubApi({ ...siteConfig, 'GET /me': ok(makeUser()) })
    const { router } = await load()
    await router.push('/gallery')
    await router.push('/gallery?page=2')
    expect(requests.filter(item => item === 'GET /me')).toHaveLength(1)
    await router.push('/stats')
    expect(requests.filter(item => item === 'GET /me')).toHaveLength(2)
  })

  it('checks the account on a query change after another tab signed in as someone else', async () => {
    storeUser(makeUser())
    let current = makeUser()
    stubApi({ ...siteConfig, 'GET /me': () => ok(current)() })
    const { router, session } = await load()
    await router.push('/gallery')
    current = makeUser({ id: 8, username: 'bob' })
    storeUser(current)
    await router.push('/gallery?page=2')
    expect(session.value.username).toBe('bob')
  })

  it.each([
    ['a plain user', makeUser({ permission: { codes: ['user:list'], bucket_ids: [] } }), '/upload'],
    ['an admin without the permission', makeUser({ role: 1, permission: { codes: ['tag:create'], bucket_ids: [] } }), '/upload'],
    ['an admin with a wildcard', makeUser({ role: 1, permission: { codes: ['*'], bucket_ids: [] } }), '/users'],
    ['an account that must change its password', makeUser({ id: 1, role: 1, password_change_required: true }), '/account'],
  ])('routes %s from the user list to the page it may open', async (_who, user, expected) => {
    storeUser(user)
    stubApi({ ...siteConfig, 'GET /me': ok(user) })
    const { router } = await load()
    await router.push('/users')
    expect(router.currentRoute.value.path).toBe(expected)
  })

  it('keeps bookmarks of the former addresses working', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': ok(makeUser()) })
    const { router } = await load()
    await router.push('/tags?q=cat')
    expect(router.currentRoute.value.name).toBe('Gallery')
    expect(router.currentRoute.value.query).toEqual({ q: 'cat', view: 'tags' })
  })
})

describe('page title', () => {
  it('stays when the page being left cancels the navigation', async () => {
    stubApi(siteConfig)
    const { router } = await load()
    router.addRoute({ path: '/form', meta: { title: 'Form', public: true }, component: { beforeRouteLeave: () => false, render: () => null } })
    await router.push('/form')
    const wrapper = mount(RouterView, { global: { plugins: [router] } })
    await nextTick()
    await router.push('/login')
    expect(router.currentRoute.value.path).toBe('/form')
    expect(document.title).toBe('Form - My Images')
    wrapper.unmount()
  })
})

describe('session expiry on an open page', () => {
  it('returns to login with the current page and clears the account', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /me': ok(makeUser()), 'GET /tags': problem(401, 'invalid_session') })
    const { router, api, session } = await load()
    await router.push('/gallery?q=cat')
    await expect(api.listTags()).rejects.toThrow('invalid_session')
    await vi.waitFor(() => expect(router.currentRoute.value.path).toBe('/login'))
    expect(router.currentRoute.value.query.redirect).toBe('/gallery?q=cat')
    expect(session.value).toEqual({})
    expect(localStorage.getItem('userInfo')).toBeNull()
  })

  it('ignores a late answer to a request of the account that signed out', async () => {
    storeUser(makeUser())
    let answer!: (response: Response) => void
    stubApi({ ...siteConfig, 'GET /me': ok(makeUser()), 'GET /tags': () => new Promise(resolve => { answer = resolve }) })
    const { router, api, session, clearSession, setSessionUser } = await load()
    await router.push('/gallery')
    const request = api.listTags()
    await vi.waitFor(() => expect(answer).toBeDefined())
    clearSession()
    setSessionUser(makeUser({ id: 8, username: 'bob' }))
    answer(problem(401, 'invalid_session')())
    await expect(request).rejects.toThrow('invalid_session')
    expect(session.value.username).toBe('bob')
  })

  it('leaves public pages alone', async () => {
    storeUser(makeUser())
    stubApi({ ...siteConfig, 'GET /tags': problem(401, 'invalid_session') })
    const { router, api } = await load()
    const replace = vi.spyOn(router, 'replace')
    await router.push('/login?redirect=/stats')
    await expect(api.listTags()).rejects.toThrow('invalid_session')
    expect(replace).not.toHaveBeenCalled()
    expect(router.currentRoute.value.fullPath).toBe('/login?redirect=/stats')
    expect(localStorage.getItem('userInfo')).not.toBeNull()
  })
})
