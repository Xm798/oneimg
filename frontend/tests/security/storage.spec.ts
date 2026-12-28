import { test, expect } from '@playwright/test'

test('a purge that skips images explains the next step and refreshes the list', async ({ page }) => {
  let purged = false
  await page.route('**/api/v1/storage-buckets', route => route.fulfill({
    json: { data: [{ id: 7, name: 'remote', type: 'webdav', capacity_bytes: 0, usage_bytes: 0, usage_exact: true, disabled: purged }] },
  }))
  await page.route('**/api/v1/storage-buckets/7?purge_objects=true', route => {
    purged = true
    return route.fulfill({
      status: 409,
      contentType: 'application/problem+json',
      json: { status: 409, code: 'storage_purge_incomplete', detail: '有 2 条记录的文件位置无法确定', purge: { unresolvable_images: 2 } },
    })
  })
  await page.goto('/storage')
  await page.getByRole('button', { name: '删除存储' }).click()
  const dialog = page.getByRole('dialog')
  await dialog.getByRole('radio', { name: '同时删除远端文件' }).check()
  await dialog.getByLabel('输入「remote」确认').fill('remote')
  await dialog.getByRole('button', { name: '删除存储和远端文件' }).click()
  await expect(dialog).toContainText('有 2 条记录的文件位置无法确定')
  await dialog.getByRole('button', { name: '取消' }).click()
  await expect(page.getByText('已停用', { exact: true })).toBeVisible()
})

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
