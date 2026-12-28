import { test, expect, type Page } from '@playwright/test'

const user = { id: 1, username: 'browser-test', role: 1, password_change_required: false, permission: { codes: [], bucket_ids: [] } }
const json = (data: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify({ data }) })

test.use({ storageState: { cookies: [], origins: [] } })

const loginWithRedirect = async (page: Page, redirect: string) => {
  await page.route(url => url.hostname === 'evil.example', route => route.fulfill({ contentType: 'text/html', body: 'left the site' }))
  await page.route(url => url.pathname === '/api/v1/auth/login', route => route.fulfill(json(user)))
  await page.route(url => url.pathname === '/api/v1/me', route => route.fulfill(json(user)))
  await page.goto(`/login?redirect=${redirect}`)
  await page.getByLabel('用户名', { exact: true }).fill('browser-test')
  await page.getByLabel('密码', { exact: true }).fill('browser-test-password')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await page.waitForURL(url => url.pathname !== '/login')
}

for (const redirect of [
  '//evil.example', 'https://evil.example', '/%5Cevil.example', '/%09/evil.example', '/%0A/evil.example', '/%0D/evil.example',
  // Normalizing these yields a path that starts with "//".
  '/.//evil.example', '/%252e//evil.example',
]) {
  test(`login stays on this site for redirect=${redirect}`, async ({ page, baseURL }) => {
    await loginWithRedirect(page, redirect)
    expect(new URL(page.url()).origin).toBe(baseURL)
  })
}

test('login returns to the requested page with its query and hash', async ({ page, baseURL }) => {
  await loginWithRedirect(page, encodeURIComponent('/users?q=a%20b#list'))
  const url = new URL(page.url())
  expect(url.origin + url.pathname + url.hash).toBe(`${baseURL}/users#list`)
  expect(url.searchParams.get('q')).toBe('a b')
})
