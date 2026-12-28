import { test, expect } from '@playwright/test'

test('the storage form sends the optional region', async ({ page }) => {
  let sent: { config?: Record<string, unknown> } | undefined
  await page.route('**/api/v1/storage-connection-tests', route => {
    sent = route.request().postDataJSON()
    return route.fulfill({ json: { data: { detail: '连接正常' } } })
  })
  await page.goto('/storage')
  await page.getByRole('button', { name: '添加存储' }).first().click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('button', { name: 'S3' }).click()
  await dialog.getByLabel('名称').fill('region probe')
  await dialog.getByLabel('容量').fill('1')
  await dialog.getByLabel('Endpoint').fill('https://s3.example.com')
  await dialog.getByLabel('Bucket').fill('images')
  await dialog.getByLabel('Region').fill('eu-central-1')
  await dialog.getByLabel('Access Key').fill('probe-access')
  await dialog.getByLabel('Secret Key').fill('probe-secret')
  await dialog.getByRole('button', { name: '测试连接' }).click()
  await expect(dialog.getByRole('status')).toContainText('连接正常')
  expect(sent?.config?.s3_region).toBe('eu-central-1')
})
