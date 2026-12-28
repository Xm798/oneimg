import { test, expect, type Page } from '@playwright/test'

const expireSession = (page: Page, pathname: string) => page.route(url => url.pathname === pathname, route => route.fulfill({
  status: 401,
  contentType: 'application/problem+json',
  body: JSON.stringify({ type: 'about:blank', title: 'Unauthorized', status: 401, code: 'invalid_session' }),
}))

test('a 401 on a protected page opens login once and returns there afterwards', async ({ page }) => {
  await expireSession(page, '/api/v1/images')
  const logins: string[] = []
  page.on('framenavigated', frame => {
    const url = new URL(frame.url())
    if (frame === page.mainFrame() && url.pathname === '/login') logins.push(url.pathname + url.search)
  })
  await page.goto('/gallery?q=probe')
  await expect(page).toHaveURL(/\/login\?redirect=/)
  expect(new URL(page.url()).searchParams.get('redirect')).toBe('/gallery?q=probe')
  expect(await page.evaluate(() => localStorage.getItem('userInfo'))).toBeNull()
  expect(logins).toHaveLength(1)

  // The real login would add to the attempts the fixture allows per IP.
  await page.route('**/api/v1/auth/login', route => route.fulfill({ json: { data: { id: 1, username: 'browser-test', role: 1 } } }))
  await page.unroute(url => url.pathname === '/api/v1/images')
  await page.getByLabel('用户名').fill('browser-test')
  await page.getByLabel('密码', { exact: true }).fill('browser-test-password')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page).toHaveURL(/\/gallery\?q=probe$/)
})

test('a failed login stays on the login page', async ({ page }) => {
  await page.route('**/api/v1/auth/login', route => route.fulfill({
    status: 401,
    contentType: 'application/problem+json',
    body: JSON.stringify({ status: 401, code: 'invalid_credentials', detail: '用户名或密码错误' }),
  }))
  await page.goto('/login?redirect=/stats')
  await page.getByLabel('用户名').fill('browser-test')
  await page.getByLabel('密码', { exact: true }).fill('wrong-password')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('用户名或密码错误')
  await expect(page).toHaveURL(/\/login\?redirect=\/stats$/)
})

test('an ended session does not redirect a public page', async ({ page }) => {
  await expireSession(page, '/api/v1/auth/login')
  await page.goto('/login?redirect=/stats')
  await page.getByLabel('用户名').fill('browser-test')
  await page.getByLabel('密码', { exact: true }).fill('browser-test-password')
  await page.getByRole('button', { name: '登录', exact: true }).click()
  await expect(page.getByRole('alert')).toBeVisible()
  await expect(page).toHaveURL(/\/login\?redirect=\/stats$/)
  expect(await page.evaluate(() => localStorage.getItem('userInfo'))).not.toBeNull()
})
