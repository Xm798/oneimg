import assert from 'node:assert/strict'
import { afterEach, beforeEach, describe, it } from 'node:test'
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
    assert.equal(parseRetryAfter('10'), 10)
    assert.equal(parseRetryAfter(' 2.3 '), 3)

    const futureDate = new Date(Date.now() + 30_000).toUTCString()
    const parsedFuture = parseRetryAfter(futureDate)
    assert.ok(typeof parsedFuture === 'number' && parsedFuture >= 28 && parsedFuture <= 32)

    const pastDate = new Date(Date.now() - 30_000).toUTCString()
    assert.equal(parseRetryAfter(pastDate), undefined)
    assert.equal(parseRetryAfter('0'), undefined)
    assert.equal(parseRetryAfter('-5'), undefined)
    assert.equal(parseRetryAfter(''), undefined)
    assert.equal(parseRetryAfter('   '), undefined)
    assert.equal(parseRetryAfter('not-a-date'), undefined)
    assert.equal(parseRetryAfter(null), undefined)
  })

  it('errorMessage distinguishes 429 from 503/504 with Retry-After and handles fallbacks', () => {
    const rateLimitedWithRetry = new ApiError(makeProblem({ status: 429, detail: 'Too many requests' }), 15)
    assert.equal(errorMessage(rateLimitedWithRetry, '默认提示'), '操作太频繁，请 15 秒后再试')

    const rateLimitedWithoutRetry = new ApiError(makeProblem({ status: 429, detail: 'Too many requests' }))
    assert.equal(errorMessage(rateLimitedWithoutRetry, '默认提示'), '操作太频繁，请稍后再试')

    const serviceUnavailable = new ApiError(makeProblem({ status: 503, detail: '图像处理繁忙' }), 8)
    const msg503 = errorMessage(serviceUnavailable, '默认提示')
    assert.equal(msg503, '图像处理繁忙（请约 8 秒后重试）')
    assert.equal(msg503.includes('操作太频繁'), false)

    const gatewayTimeout = new ApiError(makeProblem({ status: 504, detail: '' }), 5)
    const msg504 = errorMessage(gatewayTimeout, '服务超时')
    assert.equal(msg504, '服务超时（请约 5 秒后重试）')
    assert.equal(msg504.includes('操作太频繁'), false)

    const genericApiError = new ApiError(makeProblem({ status: 400, detail: '参数无效' }))
    assert.equal(errorMessage(genericApiError, '默认提示'), '参数无效')

    assert.equal(errorMessage(new Error('network boom'), '默认提示'), '默认提示')
    assert.equal(errorMessage('unknown', '默认提示'), '默认提示')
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
    assert.deepEqual(fieldErrors(err), {
      username: '用户名无效',
      password: '密码太短',
    })
    assert.deepEqual(fieldErrors(new ApiError(makeProblem())), {})
    assert.deepEqual(fieldErrors(new Error('other')), {})
  })

  it('resolveApiURL preserves /api/ prefix and external URLs', () => {
    assert.equal(resolveApiURL('/api/v1/users/1/avatar'), '/api/v1/users/1/avatar')
    assert.equal(resolveApiURL('https://cdn.example.com/img.webp'), 'https://cdn.example.com/img.webp')
    assert.equal(resolveApiURL('/uploads/2026/a.png'), '/uploads/2026/a.png')
  })

  it('unwrapSdkResponse handles 204, Problem errors, and network errors', () => {
    const empty = unwrapSdkResponse<void>({
      data: {},
      response: new Response(null, { status: 204 }),
    })
    assert.deepEqual(empty, { data: undefined })

    assert.throws(
      () =>
        unwrapSdkResponse({
          error: new TypeError('Failed to fetch'),
          response: undefined,
        }),
      (error: unknown) => error instanceof TransportError && error.kind === 'network',
    )
  })
})

describe('generated SDK integration', () => {
  const originalFetch = globalThis.fetch
  const originalDocument = (globalThis as { document?: { cookie: string } }).document
  const originalBaseUrl = generatedClient.getConfig().baseUrl

  beforeEach(() => {
    generatedClient.setConfig({ baseUrl: 'http://localhost/api/v1' })
    ;(globalThis as { document?: { cookie: string } }).document = {
      cookie: 'other=1; oneimg-csrf=csrf%2Btoken-123',
    }
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    generatedClient.setConfig({ baseUrl: originalBaseUrl })
    if (originalDocument === undefined) {
      delete (globalThis as { document?: { cookie: string } }).document
    } else {
      ;(globalThis as { document?: { cookie: string } }).document = originalDocument
    }
  })

  it('routes api.login through generatedClient, attaches X-OneImg-CSRF, and unwraps data', async () => {
    let capturedRequest: Request | undefined
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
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
    }) as typeof fetch

    const user = await api.login({ username: 'alice', password: 'secret' })
    assert.ok(capturedRequest)
    assert.equal(capturedRequest.method, 'POST')
    assert.equal(new URL(capturedRequest.url).pathname, '/api/v1/auth/login')
    assert.equal(capturedRequest.headers.get('X-OneImg-CSRF'), 'csrf+token-123')
    assert.deepEqual(JSON.parse(await capturedRequest.text()), { username: 'alice', password: 'secret' })
    assert.equal(user.username, 'alice')
    assert.equal(user.id, 1)
  })

  it('does not attach X-OneImg-CSRF on GET requests', async () => {
    let capturedRequest: Request | undefined
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
      capturedRequest = input
      return new Response(JSON.stringify({ data: { site: { title: 'OneImg' } } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    }) as typeof fetch

    const config = await api.getPublicConfig()
    assert.ok(capturedRequest)
    assert.equal(capturedRequest.method, 'GET')
    assert.equal(capturedRequest.headers.get('X-OneImg-CSRF'), null)
    assert.deepEqual(config, { site: { title: 'OneImg' } })
  })

  it('handles 204 No Content cleanly on api.deleteImage without JSON parse error', async () => {
    let capturedRequest: Request | undefined
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
      capturedRequest = input
      return new Response(null, { status: 204 })
    }) as typeof fetch

    const result = await api.deleteImage(42)
    assert.equal(result, undefined)
    assert.ok(capturedRequest)
    assert.equal(capturedRequest.method, 'DELETE')
    assert.equal(new URL(capturedRequest.url).pathname, '/api/v1/images/42')
    assert.equal(capturedRequest.headers.get('X-OneImg-CSRF'), 'csrf+token-123')
  })

  it('keeps the status of an error response that is not JSON', async () => {
    globalThis.fetch = (async () => new Response('<html>Bad Gateway</html>', { status: 502, headers: { 'Content-Type': 'text/html' } })) as typeof fetch
    await assert.rejects(() => api.me(), (error: unknown) => error instanceof ApiError && error.problem.status === 502)
  })

  it('reports an unreadable success response as a failure', async () => {
    for (const contentType of ['text/html', 'application/json']) {
      globalThis.fetch = (async () => new Response('<html>', { status: 200, headers: { 'Content-Type': contentType } })) as typeof fetch
      await assert.rejects(() => api.me())
    }
  })

  it('reports a failed fetch as a network error', async () => {
    globalThis.fetch = (async () => { throw new TypeError('Failed to fetch') }) as typeof fetch
    await assert.rejects(() => api.me(), (error: unknown) => errorMessage(error, 'fallback') === '网络连接失败')
  })

  it('throws ApiError with problem and retryAfter on non-2xx responses', async () => {
    globalThis.fetch = (async () =>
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
      )) as typeof fetch

    await assert.rejects(
      () => api.importImage({ url: 'https://example.com/a.png' }),
      (error: unknown) => {
        assert.ok(error instanceof ApiError)
        assert.equal(error.problem.status, 503)
        assert.equal(error.problem.code, 'image_processing_busy')
        assert.equal(error.problem.detail, '图像处理繁忙，请稍后再试')
        assert.equal(error.retryAfter, 12)
        assert.equal(errorMessage(error, 'fallback'), '图像处理繁忙，请稍后再试（请约 12 秒后重试）')
        return true
      },
    )
  })

  it('forwards query params cleanly in api.listImagesPage and preserves meta.pagination', async () => {
    let capturedUrl: URL | undefined
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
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
    }) as typeof fetch

    const envelope = await api.listImagesPage({ page: 2, page_size: 20, q: 'hello', tag_ids: '3,4' })
    assert.ok(capturedUrl)
    assert.equal(capturedUrl.pathname, '/api/v1/images')
    assert.equal(capturedUrl.searchParams.get('page'), '2')
    assert.equal(capturedUrl.searchParams.get('page_size'), '20')
    assert.equal(capturedUrl.searchParams.get('q'), 'hello')
    assert.equal(capturedUrl.searchParams.get('tag_ids'), '3,4')
    assert.equal(envelope.data.length, 1)
    assert.equal(envelope.data[0]?.id, 10)
    assert.deepEqual(envelope.meta?.pagination, {
      page: 2,
      page_size: 20,
      total: 35,
      total_pages: 2,
    })
  })

  it('sends multipart FormData with boundary and CSRF header in api.updateMyAvatar', async () => {
    let capturedRequest: Request | undefined
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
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
    }) as typeof fetch

    const avatar = new File(['png-bytes'], 'avatar.png', { type: 'image/png' })
    const user = await api.updateMyAvatar(avatar)

    assert.ok(capturedRequest)
    assert.equal(capturedRequest.method, 'PUT')
    assert.equal(new URL(capturedRequest.url).pathname, '/api/v1/me/avatar')
    assert.equal(capturedRequest.headers.get('X-OneImg-CSRF'), 'csrf+token-123')
    const contentType = capturedRequest.headers.get('Content-Type') ?? ''
    assert.match(contentType, /^multipart\/form-data;\s*boundary=/)

    const formData = await capturedRequest.formData()
    const uploaded = formData.get('avatar')
    assert.ok(uploaded instanceof File)
    assert.equal(uploaded.name, 'avatar.png')
    assert.equal(await uploaded.text(), 'png-bytes')
    assert.equal(user.avatar_url, '/api/v1/users/1/avatar?v=2')
  })

  it('routes deleteBucket, setBucketDisabled, and getSettings cleanly', async () => {
    const requests: { method: string; path: string; search: string }[] = []
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      assert.ok(input instanceof Request)
      const url = new URL(input.url)
      requests.push({ method: input.method, path: url.pathname, search: url.search })
      if (input.method === 'DELETE') {
        return new Response(null, { status: 204 })
      }
      return new Response(JSON.stringify({ data: { id: 7, disabled: url.pathname.endsWith('/disable') } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      })
    }) as typeof fetch

    await api.deleteBucket(7, true)
    await api.deleteBucket(7, false)
    await api.setBucketDisabled(7, true)
    await api.setBucketDisabled(7, false)
    await api.getSettings('upload')

    assert.deepEqual(requests, [
      { method: 'DELETE', path: '/api/v1/storage-buckets/7', search: '?purge_objects=true' },
      { method: 'DELETE', path: '/api/v1/storage-buckets/7', search: '' },
      { method: 'POST', path: '/api/v1/storage-buckets/7/disable', search: '' },
      { method: 'POST', path: '/api/v1/storage-buckets/7/enable', search: '' },
      { method: 'GET', path: '/api/v1/settings', search: '?groups=upload' },
    ])
  })
})

describe('session expiry', () => {
  const originalFetch = globalThis.fetch
  const originalBaseUrl = generatedClient.getConfig().baseUrl
  const globals = globalThis as { document?: { cookie: string }; XMLHttpRequest?: unknown }
  let expired = 0

  beforeEach(() => {
    generatedClient.setConfig({ baseUrl: 'http://localhost/api/v1' })
    globals.document = { cookie: 'oneimg-csrf=first' }
    expired = 0
    onSessionExpired(() => { expired++ })
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    generatedClient.setConfig({ baseUrl: originalBaseUrl })
    onSessionExpired(() => {})
    delete globals.document
    delete globals.XMLHttpRequest
  })

  const unauthorized = (code: string) =>
    new Response(JSON.stringify(makeProblem({ status: 401, code })), { status: 401, headers: { 'Content-Type': 'application/problem+json' } })

  const respondWith = (code: string, beforeResponse = () => {}) => {
    globalThis.fetch = (async () => {
      beforeResponse()
      return unauthorized(code)
    }) as typeof fetch
  }

  it('reports an ended session and leaves the error for the caller', async () => {
    for (const code of ['authentication_required', 'invalid_session']) {
      respondWith(code)
      await assert.rejects(() => api.listTags(), (error: unknown) => error instanceof ApiError && error.problem.code === code)
    }
    assert.equal(expired, 2)
  })

  it('reports once when several requests of one session fail together', async () => {
    respondWith('invalid_session')
    await Promise.allSettled([api.listTags(), api.listBuckets(), api.dashboardStats()])
    assert.equal(expired, 1)
  })

  it('ignores 401s that reject a credential', async () => {
    for (const code of ['invalid_credentials', 'current_password_invalid', 'passkey_login_failed']) {
      respondWith(code)
      await assert.rejects(() => api.login({ username: 'alice', password: 'wrong' }))
    }
    assert.equal(expired, 0)
  })

  it('leaves GET /me and logout to their callers', async () => {
    respondWith('invalid_session')
    await assert.rejects(() => api.me())
    await assert.rejects(() => api.logout())
    assert.equal(expired, 0)
    await assert.rejects(() => api.updateMe({}))
    assert.equal(expired, 1)
  })

  it('ignores a response to a request sent under a previous session', async () => {
    respondWith('invalid_session', endSession)
    await assert.rejects(() => api.listTags())
    respondWith('invalid_session', () => { globals.document = { cookie: 'oneimg-csrf=second' } })
    await assert.rejects(() => api.listTags())
    assert.equal(expired, 0)
  })

  it('covers the XHR upload', async () => {
    globals.XMLHttpRequest = class {
      upload = {}
      status = 401
      responseText = JSON.stringify(makeProblem({ status: 401, code: 'invalid_session' }))
      onload = () => {}
      open() {}
      setRequestHeader() {}
      getResponseHeader() { return null }
      send() { queueMicrotask(() => this.onload()) }
    }
    await assert.rejects(() => api.uploadImages(new FormData()), ApiError)
    assert.equal(expired, 1)
  })
})
