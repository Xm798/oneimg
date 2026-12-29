// @vitest-environment node
import { afterEach, assert, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  api,
  ApiError,
  endSession,
  errorMessage,
  fieldErrors,
  generatedClient,
  onSessionExpired,
  parseRetryAfter,
  resolveApiURL,
  TransportError,
  unwrapSdkResponse,
  type Problem,
} from '../../src/api/client'
import { problem } from './support'

const makeProblem = (overrides: Partial<Problem> = {}): Problem => ({
  type: 'about:blank',
  title: 'Error',
  status: 400,
  detail: '请求失败',
  code: 'bad_request',
  instance: '/api/v1/test',
  request_id: 'req-1',
  ...overrides,
})

describe('client helpers', () => {
  it('parseRetryAfter parses integer seconds, HTTP dates, and rejects invalid/past values', () => {
    expect(parseRetryAfter('10')).toBe(10)
    expect(parseRetryAfter(' 2.3 ')).toBe(3)

    const futureDate = new Date(Date.now() + 30_000).toUTCString()
    const parsedFuture = parseRetryAfter(futureDate)
    assert(typeof parsedFuture === 'number' && parsedFuture >= 28 && parsedFuture <= 32)

    const pastDate = new Date(Date.now() - 30_000).toUTCString()
    expect(parseRetryAfter(pastDate)).toBe(undefined)
    expect(parseRetryAfter('0')).toBe(undefined)
    expect(parseRetryAfter('-5')).toBe(undefined)
    expect(parseRetryAfter('')).toBe(undefined)
    expect(parseRetryAfter('   ')).toBe(undefined)
    expect(parseRetryAfter('not-a-date')).toBe(undefined)
    expect(parseRetryAfter(null)).toBe(undefined)
  })

  it('errorMessage distinguishes 429 from 503/504 with Retry-After and handles fallbacks', () => {
    const rateLimitedWithRetry = new ApiError(makeProblem({ status: 429, detail: 'Too many requests' }), 15)
    expect(errorMessage(rateLimitedWithRetry, '默认提示')).toBe('操作太频繁，请 15 秒后再试')

    const rateLimitedWithoutRetry = new ApiError(makeProblem({ status: 429, detail: 'Too many requests' }))
    expect(errorMessage(rateLimitedWithoutRetry, '默认提示')).toBe('操作太频繁，请稍后再试')

    const serviceUnavailable = new ApiError(makeProblem({ status: 503, detail: '图像处理繁忙' }), 8)
    const msg503 = errorMessage(serviceUnavailable, '默认提示')
    expect(msg503).toBe('图像处理繁忙（请约 8 秒后重试）')
    expect(msg503.includes('操作太频繁')).toBe(false)

    const gatewayTimeout = new ApiError(makeProblem({ status: 504, detail: '' }), 5)
    const msg504 = errorMessage(gatewayTimeout, '服务超时')
    expect(msg504).toBe('服务超时（请约 5 秒后重试）')
    expect(msg504.includes('操作太频繁')).toBe(false)

    const genericApiError = new ApiError(makeProblem({ status: 400, detail: '参数无效' }))
    expect(errorMessage(genericApiError, '默认提示')).toBe('参数无效')

    expect(errorMessage(new Error('network boom'), '默认提示')).toBe('默认提示')
    expect(errorMessage('unknown', '默认提示')).toBe('默认提示')
  })

  it('fieldErrors extracts field map from ApiError', () => {
    const err = new ApiError(
      makeProblem({
        status: 422,
        errors: [
          { field: 'username', code: 'invalid', message: '用户名无效' },
          { field: 'password', code: 'too_short', message: '密码太短' },
        ],
      }),
    )
    expect(fieldErrors(err)).toStrictEqual({
      username: '用户名无效',
      password: '密码太短',
    })
    expect(fieldErrors(new ApiError(makeProblem()))).toStrictEqual({})
    expect(fieldErrors(new Error('other'))).toStrictEqual({})
  })

  it('resolveApiURL preserves /api/ prefix and external URLs', () => {
    expect(resolveApiURL('/api/v1/users/1/avatar')).toBe('/api/v1/users/1/avatar')
    expect(resolveApiURL('https://cdn.example.com/img.webp')).toBe('https://cdn.example.com/img.webp')
    expect(resolveApiURL('/uploads/2026/a.png')).toBe('/uploads/2026/a.png')
  })

  it('unwrapSdkResponse handles 204, Problem errors, and network errors', () => {
    const empty = unwrapSdkResponse<void>({
      data: {},
      response: new Response(null, { status: 204 }),
    })
    expect(empty).toStrictEqual({ data: undefined })

    expect(() => unwrapSdkResponse({ error: new TypeError('Failed to fetch'), response: undefined }))
      .toThrow(expect.toSatisfy((error: unknown) => error instanceof TransportError && error.kind === 'network'))
  })
})

describe('generated SDK integration', () => {
  const originalBaseUrl = generatedClient.getConfig().baseUrl

  beforeEach(() => {
    generatedClient.setConfig({ baseUrl: 'http://localhost/api/v1' })
    vi.stubGlobal('document', { cookie: 'other=1; oneimg-csrf=csrf%2Btoken-123' })
  })

  afterEach(() => {
    generatedClient.setConfig({ baseUrl: originalBaseUrl })
  })

  it('routes api.login through generatedClient, attaches X-OneImg-CSRF, and unwraps data', async () => {
    let capturedRequest: Request | undefined
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      capturedRequest = input
      return new Response(
        JSON.stringify({
          data: {
            id: 1,
            username: 'alice',
            avatar_url: null,
            role: 1,
            permission: { codes: ['*'], bucket_ids: [] },
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            password_change_required: false,
            bootstrap_verification_required: false,
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    const user = await api.login({ username: 'alice', password: 'secret' })
    assert(capturedRequest)
    expect(capturedRequest.method).toBe('POST')
    expect(new URL(capturedRequest.url).pathname).toBe('/api/v1/auth/login')
    expect(capturedRequest.headers.get('X-OneImg-CSRF')).toBe('csrf+token-123')
    expect(JSON.parse(await capturedRequest.text())).toStrictEqual({ username: 'alice', password: 'secret' })
    expect(user.username).toBe('alice')
    expect(user.id).toBe(1)
  })

  it('does not attach X-OneImg-CSRF on GET requests', async () => {
    let capturedRequest: Request | undefined
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      capturedRequest = input
      return new Response(JSON.stringify({ data: { site: { title: 'OneImg' } } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    })

    const config = await api.getPublicConfig()
    assert(capturedRequest)
    expect(capturedRequest.method).toBe('GET')
    expect(capturedRequest.headers.get('X-OneImg-CSRF')).toBe(null)
    expect(config).toStrictEqual({ site: { title: 'OneImg' } })
  })

  it('handles 204 No Content cleanly on api.deleteImage without JSON parse error', async () => {
    let capturedRequest: Request | undefined
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      capturedRequest = input
      return new Response(null, { status: 204 })
    })

    const result = await api.deleteImage(42)
    expect(result).toBe(undefined)
    assert(capturedRequest)
    expect(capturedRequest.method).toBe('DELETE')
    expect(new URL(capturedRequest.url).pathname).toBe('/api/v1/images/42')
    expect(capturedRequest.headers.get('X-OneImg-CSRF')).toBe('csrf+token-123')
  })

  it('keeps the status of an error response that is not JSON', async () => {
    vi.stubGlobal('fetch', async () => new Response('<html>Bad Gateway</html>', { status: 502, headers: { 'Content-Type': 'text/html' } }))
    await expect(() => api.me()).rejects.toSatisfy((error: unknown) => error instanceof ApiError && error.problem.status === 502)
  })

  it('reports an unreadable success response as a failure', async () => {
    for (const contentType of ['text/html', 'application/json']) {
      vi.stubGlobal('fetch', async () => new Response('<html>', { status: 200, headers: { 'Content-Type': contentType } }))
      await expect(() => api.me()).rejects.toThrow()
    }
  })

  it('reports a failed fetch as a network error', async () => {
    vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch') })
    await expect(() => api.me()).rejects.toSatisfy((error: unknown) => errorMessage(error, 'fallback') === '网络连接失败')
  })

  it('throws ApiError with problem and retryAfter on non-2xx responses', async () => {
    vi.stubGlobal('fetch', async () =>
      new Response(
        JSON.stringify(
          makeProblem({
            status: 503,
            code: 'image_processing_busy',
            detail: '图像处理繁忙，请稍后再试',
          }),
        ),
        {
          status: 503,
          headers: {
            'Content-Type': 'application/problem+json',
            'Retry-After': '12',
          },
        },
      ))

    const error: unknown = await api.importImage({ url: 'https://example.com/a.png' }).catch(reason => reason)
    assert(error instanceof ApiError)
    expect(error.problem.status).toBe(503)
    expect(error.problem.code).toBe('image_processing_busy')
    expect(error.problem.detail).toBe('图像处理繁忙，请稍后再试')
    expect(error.retryAfter).toBe(12)
    expect(errorMessage(error, 'fallback')).toBe('图像处理繁忙，请稍后再试（请约 12 秒后重试）')
  })

  it('forwards query params cleanly in api.listImagesPage and preserves meta.pagination', async () => {
    let capturedUrl: URL | undefined
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      capturedUrl = new URL(input.url)
      return new Response(
        JSON.stringify({
          data: [{ id: 10, file_name: 'hello.webp' }],
          meta: {
            pagination: { page: 2, page_size: 20, total: 35, total_pages: 2 },
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    const envelope = await api.listImagesPage({ page: 2, page_size: 20, q: 'hello', tag_ids: '3,4' })
    assert(capturedUrl)
    expect(capturedUrl.pathname).toBe('/api/v1/images')
    expect(capturedUrl.searchParams.get('page')).toBe('2')
    expect(capturedUrl.searchParams.get('page_size')).toBe('20')
    expect(capturedUrl.searchParams.get('q')).toBe('hello')
    expect(capturedUrl.searchParams.get('tag_ids')).toBe('3,4')
    expect(envelope.data.length).toBe(1)
    expect(envelope.data[0]?.id).toBe(10)
    expect(envelope.meta?.pagination).toStrictEqual({
      page: 2,
      page_size: 20,
      total: 35,
      total_pages: 2,
    })
  })

  it('sends multipart FormData with boundary and CSRF header in api.updateMyAvatar', async () => {
    let capturedRequest: Request | undefined
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      capturedRequest = input
      return new Response(
        JSON.stringify({
          data: {
            id: 1,
            username: 'alice',
            avatar_url: '/api/v1/users/1/avatar?v=2',
            role: 1,
            permission: { codes: ['*'], bucket_ids: [] },
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            password_change_required: false,
            bootstrap_verification_required: false,
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      )
    })

    const avatar = new File(['png-bytes'], 'avatar.png', { type: 'image/png' })
    const user = await api.updateMyAvatar(avatar)

    assert(capturedRequest)
    expect(capturedRequest.method).toBe('PUT')
    expect(new URL(capturedRequest.url).pathname).toBe('/api/v1/me/avatar')
    expect(capturedRequest.headers.get('X-OneImg-CSRF')).toBe('csrf+token-123')
    const contentType = capturedRequest.headers.get('Content-Type') ?? ''
    expect(contentType).toMatch(/^multipart\/form-data;\s*boundary=/)

    const formData = await capturedRequest.formData()
    const uploaded = formData.get('avatar')
    assert(uploaded instanceof File)
    expect(uploaded.name).toBe('avatar.png')
    expect(await uploaded.text()).toBe('png-bytes')
    expect(user.avatar_url).toBe('/api/v1/users/1/avatar?v=2')
  })

  it('routes deleteBucket, setBucketDisabled, and getSettings cleanly', async () => {
    const requests: { method: string; path: string; search: string }[] = []
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
      assert(input instanceof Request)
      const url = new URL(input.url)
      requests.push({ method: input.method, path: url.pathname, search: url.search })
      if (input.method === 'DELETE') {
        return new Response(null, { status: 204 })
      }
      return new Response(JSON.stringify({ data: { id: 7, disabled: url.pathname.endsWith('/disable') } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    })

    await api.deleteBucket(7, true)
    await api.deleteBucket(7, false)
    await api.setBucketDisabled(7, true)
    await api.setBucketDisabled(7, false)
    await api.getSettings('upload')

    expect(requests).toStrictEqual([
      { method: 'DELETE', path: '/api/v1/storage-buckets/7', search: '?purge_objects=true' },
      { method: 'DELETE', path: '/api/v1/storage-buckets/7', search: '' },
      { method: 'POST', path: '/api/v1/storage-buckets/7/disable', search: '' },
      { method: 'POST', path: '/api/v1/storage-buckets/7/enable', search: '' },
      { method: 'GET', path: '/api/v1/settings', search: '?groups=upload' },
    ])
  })
})

describe('session expiry', () => {
  const originalBaseUrl = generatedClient.getConfig().baseUrl
  let expired = 0

  beforeEach(() => {
    generatedClient.setConfig({ baseUrl: 'http://localhost/api/v1' })
    vi.stubGlobal('document', { cookie: 'oneimg-csrf=first' })
    expired = 0
    onSessionExpired(() => { expired++ })
  })

  afterEach(() => {
    generatedClient.setConfig({ baseUrl: originalBaseUrl })
    onSessionExpired(() => {})
  })

  const respondWith = (code: string, beforeResponse = () => {}) => {
    vi.stubGlobal('fetch', async () => {
      beforeResponse()
      return problem(401, code)()
    })
  }

  it('reports an ended session and leaves the error for the caller', async () => {
    for (const code of ['authentication_required', 'invalid_session']) {
      respondWith(code)
      await expect(() => api.listTags()).rejects.toSatisfy((error: unknown) => error instanceof ApiError && error.problem.code === code)
    }
    expect(expired).toBe(2)
  })

  it('reports once when several requests of one session fail together', async () => {
    respondWith('invalid_session')
    await Promise.allSettled([api.listTags(), api.listBuckets(), api.dashboardStats()])
    expect(expired).toBe(1)
  })

  it('ignores 401s that reject a credential', async () => {
    for (const code of ['invalid_credentials', 'current_password_invalid', 'passkey_login_failed']) {
      respondWith(code)
      await expect(() => api.login({ username: 'alice', password: 'wrong' })).rejects.toThrow()
    }
    expect(expired).toBe(0)
  })

  it('leaves GET /me and logout to their callers', async () => {
    respondWith('invalid_session')
    await expect(() => api.me()).rejects.toThrow()
    await expect(() => api.logout()).rejects.toThrow()
    expect(expired).toBe(0)
    await expect(() => api.updateMe({})).rejects.toThrow()
    expect(expired).toBe(1)
  })

  it('ignores a response to a request sent under a previous session', async () => {
    respondWith('invalid_session', endSession)
    await expect(() => api.listTags()).rejects.toThrow()
    respondWith('invalid_session', () => { vi.stubGlobal('document', { cookie: 'oneimg-csrf=second' }) })
    await expect(() => api.listTags()).rejects.toThrow()
    expect(expired).toBe(0)
  })

  it('covers the XHR upload', async () => {
    vi.stubGlobal('XMLHttpRequest', class {
      upload = {}
      status = 401
      responseText = JSON.stringify(makeProblem({ status: 401, code: 'invalid_session' }))
      onload = () => {}
      open() {}
      setRequestHeader() {}
      getResponseHeader() { return null }
      send() { queueMicrotask(() => this.onload()) }
    })
    await expect(() => api.uploadImages(new FormData())).rejects.toThrow(ApiError)
    expect(expired).toBe(1)
  })
})
