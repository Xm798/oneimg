import type {
  CreatedPersonalAccessToken,
  CreateTokenRequest,
  CreateUserRequest,
  DashboardStats,
  Image,
  ImageImportRequest,
  ListImagesData,
  ListUsersData,
  ManagedUser,
  PersonalAccessToken,
  Problem,
  SettingsPatch,
  StorageBucket,
  StorageConnectionTestRequest,
  StorageRequest,
  Tag,
  TagUsage,
  TrendPoint,
  UpdateMeRequest,
  UpdateUserData,
  UploadBatch,
  User,
} from './generated/types.gen'
import { client as generatedClient } from './generated/client.gen'
import * as sdk from './generated/sdk.gen'

export type { CreatedPersonalAccessToken, CreateTokenRequest, DashboardStats, FieldProblem, Image, ManagedUser, PersonalAccessToken, Problem, StorageBucket, StorageConfig, StorageConnectionTestRequest, StorageRequest, Tag, TagUsage, TrendPoint, UploadBatch, User } from './generated/types.gen'

/** Declared by hand: the OpenAPI response of GET /me/passkeys is a generic DataEnvelope. */
export interface PasskeyRecord {
  id: number
  name: string
  created_at: string
  last_used_at: string | null
}

export type ListImagesQuery = NonNullable<ListImagesData['query']>
export type ListUsersQuery = NonNullable<ListUsersData['query']>

/** Covers 30 days, 12 weeks, 12 months or 5 years, respectively. */
export type TrendPeriod = 'day' | 'week' | 'month' | 'year'

export type Envelope<T> = { data: T; meta?: { pagination?: { page: number; page_size: number; total: number; total_pages: number } } }

export type SdkResult<T = unknown> = {
  data?: T
  error?: unknown
  response?: Response
}

export class ApiError extends Error {
  problem: Problem
  /** Seconds, from the Retry-After header */
  retryAfter?: number
  constructor(problem: Problem, retryAfter?: number) {
    super(problem?.detail || 'API request failed')
    this.name = 'ApiError'
    this.problem = problem
    this.retryAfter = retryAfter
  }
}

/** No usable response. result_unknown: the server reported success with an unreadable body, so the record may exist. */
export class TransportError extends Error {
  kind: 'network' | 'aborted' | 'result_unknown'
  constructor(kind: TransportError['kind']) {
    super(kind)
    this.name = 'TransportError'
    this.kind = kind
  }
}

const transportMessages: Record<TransportError['kind'], string | undefined> = {
  network: '网络连接失败',
  aborted: undefined,
  result_unknown: '上传结果未知，请到图库确认',
}

/** A 403 or 409 means the caller acted on stale roles or permissions; reload before retrying. */
export const isStaleError = (error: unknown) => error instanceof ApiError && [403, 409].includes(Number(error.problem?.status))

export function parseRetryAfter(value: string | null): number | undefined {
  if (!value) return undefined
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const seconds = Number(trimmed)
  if (Number.isFinite(seconds) && seconds > 0) return Math.ceil(seconds)
  const timestamp = Date.parse(trimmed)
  if (!Number.isNaN(timestamp)) {
    const diff = Math.ceil((timestamp - Date.now()) / 1000)
    return diff > 0 ? diff : undefined
  }
  return undefined
}

export const errorMessage = (error: unknown, fallback: string) => {
  if (error instanceof TransportError) return transportMessages[error.kind] ?? fallback
  if (!(error instanceof ApiError)) return fallback
  if (error.problem?.status === 429) {
    return error.retryAfter ? `操作太频繁，请 ${error.retryAfter} 秒后再试` : '操作太频繁，请稍后再试'
  }
  const detail = error.problem?.detail || fallback
  if (error.retryAfter) return `${detail}（请约 ${error.retryAfter} 秒后重试）`
  return detail
}

/** Messages keyed by field name. */
export const fieldErrors = (error: unknown): Record<string, string> => {
  if (!(error instanceof ApiError)) return {}
  return Object.fromEntries((error.problem?.errors ?? []).map(item => [item.field, item.message]))
}

const baseURL = (import.meta.env?.VITE_API_BASE_URL || '').replace(/\/$/, '')

/** Proxies may answer with HTML, which leaves only the status code. */
const responseError = (status: number, payload: unknown, retryAfterHeader: string | null) =>
  new ApiError({ status, ...(payload && typeof payload === 'object' ? payload : {}) } as Problem, parseRetryAfter(retryAfterHeader))

/** Prefixes API paths returned by the server, such as avatar_url, with the API base URL. */
export const resolveApiURL = (path: string) => (path.startsWith('/api/') ? `${baseURL}${path}` : path)

function csrfToken(): string | undefined {
  const value = document.cookie.split('; ').find(item => item.startsWith('oneimg-csrf='))?.slice('oneimg-csrf='.length)
  return value ? decodeURIComponent(value) : undefined
}

// Login issues a fresh CSRF cookie and logout drops it, so together with the local
// counter it tells which login session a request was sent under, across tabs too.
let sessionEpoch = 0
const sessionStamp = () => `${sessionEpoch}:${csrfToken() ?? ''}`
export const endSession = () => { sessionEpoch++ }

let sessionExpiredHandler: (() => void) | undefined
export const onSessionExpired = (handler: () => void) => { sessionExpiredHandler = handler }

/** Other 401 codes reject a password or passkey and leave the session intact. */
const SESSION_EXPIRED_CODES = ['authentication_required', 'invalid_session']

function reportUnauthorized(payload: unknown, sentUnder: string | undefined) {
  const code = (payload as Problem | null)?.code
  if (!code || !SESSION_EXPIRED_CODES.includes(code) || sentUnder !== sessionStamp()) return
  endSession()
  sessionExpiredHandler?.()
}

const sentUnder = new WeakMap<Request, string>()

generatedClient.setConfig({ baseUrl: `${baseURL}/api/v1`, credentials: 'include' })
generatedClient.interceptors.request.use(request => {
  sentUnder.set(request, sessionStamp())
  if (['GET', 'HEAD', 'OPTIONS'].includes(request.method.toUpperCase())) return request
  const token = csrfToken()
  if (!token) return request
  request.headers.set('X-OneImg-CSRF', token)
  return request
})

// The router guard handles GET /me with the page being opened as the return address,
// and a 401 from logout is what the user asked for.
generatedClient.interceptors.response.use(async (response, request) => {
  if (response.status !== 401) return response
  const { pathname } = new URL(request.url)
  if (pathname.endsWith('/auth/logout') || (request.method === 'GET' && pathname.endsWith('/me'))) return response
  reportUnauthorized(await response.clone().json().catch(() => null), sentUnder.get(request))
  return response
})

export { generatedClient }

export function unwrapSdkResponse<T>({ data, error, response }: SdkResult): Envelope<T> {
  if (!response) throw new TransportError('network')
  if (!response.ok) throw responseError(response.status, error, response.headers.get('Retry-After'))
  if (response.status === 204) return { data: undefined as T }
  if (!data || typeof data !== 'object' || !('data' in data)) throw error ?? new Error('Response has no data envelope')
  return data as Envelope<T>
}

async function unwrapEnvelope<T>(promise: Promise<SdkResult>): Promise<Envelope<T>> {
  return unwrapSdkResponse<T>(await promise)
}

async function unwrapData<T>(promise: Promise<SdkResult>): Promise<T> {
  return (await unwrapEnvelope<T>(promise)).data
}

export const api = {
  getPublicConfig: () => unwrapData<Record<string, unknown>>(sdk.getPublicConfig()),
  login: (body: { username: string; password: string }) => unwrapData<User>(sdk.login({ body })),
  register: (body: { username: string; password: string }) => unwrapData<User>(sdk.register({ body })),
  logout: () => unwrapData<void>(sdk.logout()),
  me: () => unwrapData<User>(sdk.getMe()),
  updateMe: (body: Record<string, unknown>) => unwrapData<{ user: User; reauthentication_required: boolean }>(sdk.updateMe({ body: body as UpdateMeRequest })),
  listTags: () => unwrapData<TagUsage[]>(sdk.listTags()),
  createTag: (name: string) => unwrapData<Tag>(sdk.createTag({ body: { name } })),
  updateTag: (id: number, name: string) => unwrapData<Tag>(sdk.updateTag({ path: { id }, body: { name } })),
  deleteTag: (id: number) => unwrapData<void>(sdk.deleteTag({ path: { id } })),
  listImagesPage: (query: ListImagesQuery) => unwrapEnvelope<Image[]>(sdk.listImages({ query })),
  getImage: (id: number) => unwrapData<Image>(sdk.getImage({ path: { id } })),
  deleteImage: (id: number) => unwrapData<void>(sdk.deleteImage({ path: { id } })),
  addImageTag: (imageId: number, tagId: number) => unwrapData<void>(sdk.addImageTag({ path: { image_id: imageId, tag_id: tagId } })),
  removeImageTag: (imageId: number, tagId: number) => unwrapData<void>(sdk.removeImageTag({ path: { image_id: imageId, tag_id: tagId } })),
  updateImageTags: (body: { image_ids: number[]; add_tag_ids?: number[]; remove_tag_ids?: number[] }) => unwrapData<unknown>(sdk.updateImageTags({ body })),
  listImageStorages: () => unwrapData<{ id: number; name: string; type: string; disabled: boolean }[]>(sdk.listImageStorages()),
  uploadImages: (form: FormData, onProgress?: (value: number) => void) => uploadWithProgress<UploadBatch>(`${baseURL}/api/v1/images`, form, onProgress),
  importImage: (body: Record<string, unknown>) => unwrapData<Image>(sdk.importImage({ body: body as ImageImportRequest })),
  uploadOptions: () => unwrapData<Record<string, unknown>>(sdk.getUploadOptions()),
  dashboardStats: () => unwrapData<DashboardStats>(sdk.getDashboardStats()),
  imageStats: (period: TrendPeriod) => unwrapData<TrendPoint[]>(sdk.getImageStats({ query: { period } })),
  listBuckets: () => unwrapData<StorageBucket[]>(sdk.listStorageBuckets()),
  createBucket: (body: StorageRequest) => unwrapData<StorageBucket>(sdk.createStorageBucket({ body })),
  /** config takes only the fields to change; an empty secret keeps the stored one. */
  updateBucket: (id: number, body: StorageRequest) => unwrapData<StorageBucket>(sdk.updateStorageBucket({ path: { id }, body })),
  /** purgeObjects also deletes the remote files that no other record references. */
  deleteBucket: (id: number, purgeObjects = false) => unwrapData<void>(sdk.deleteStorageBucket({ path: { id }, query: purgeObjects ? { purge_objects: true } : undefined })),
  setBucketDisabled: (id: number, disabled: boolean) => unwrapData<StorageBucket>(disabled ? sdk.disableStorageBucket({ path: { id } }) : sdk.enableStorageBucket({ path: { id } })),
  testBucketConnection: (body: StorageConnectionTestRequest) => unwrapData<{ detail: string }>(sdk.testStorageConnection({ body })),
  listUsersPage: (query: ListUsersQuery) => unwrapEnvelope<ManagedUser[]>(sdk.listUsers({ query })),
  createUser: (body: { username: string; password: string; role: number }) => unwrapData<User>(sdk.createUser({ body: body as CreateUserRequest })),
  /** Changing the role to a plain user clears the permission codes on the server. */
  updateUser: (id: number, body: { username?: string; role?: number }) => unwrapData<User>(sdk.updateUser({ path: { id }, body: body as UpdateUserData['body'] })),
  setUserPermissions: (id: number, body: { codes: string[]; bucket_ids: number[] }) => unwrapData<User>(sdk.updateUserPermissions({ path: { id }, body })),
  resetUserPassword: (id: number) => unwrapData<{ new_password: string }>(sdk.resetUserPassword({ path: { id } })),
  revokeUserPasskeys: (id: number) => unwrapData<void>(sdk.revokeUserPasskeys({ path: { id } })),
  deleteUser: (id: number) => unwrapData<void>(sdk.deleteUser({ path: { id } })),
  /** The server crops the image to a square and converts it to WebP. */
  updateMyAvatar: (file: File) => unwrapData<User>(sdk.updateMyAvatar({ body: { avatar: file } })),
  deleteMyAvatar: () => unwrapData<User>(sdk.deleteMyAvatar()),
  listPasskeys: () => unwrapData<PasskeyRecord[]>(sdk.listPasskeys()),
  passkeyRegistrationOptions: (body: { name: string; current_password: string }) => unwrapData<{ options: unknown }>(sdk.createPasskeyRegistrationOptions({ body })),
  passkeyRegistrationVerify: (body: unknown) => unwrapData<unknown>(sdk.verifyPasskeyRegistration({ body: body as Record<string, unknown> })),
  renamePasskey: (id: number, name: string) => unwrapData<unknown>(sdk.renamePasskey({ path: { id }, body: { name } })),
  revokePasskey: (id: number, currentPassword: string) => unwrapData<void>(sdk.revokePasskey({ path: { id }, body: { current_password: currentPassword } })),
  passkeyLoginOptions: () => unwrapData<{ options: unknown }>(sdk.createPasskeyLoginOptions()),
  passkeyLoginVerify: (body: unknown) => unwrapData<User>(sdk.verifyPasskeyLogin({ body: body as Record<string, unknown> })),
  listTokens: () => unwrapData<PersonalAccessToken[]>(sdk.listPersonalTokens()),
  createToken: (body: CreateTokenRequest) => unwrapData<CreatedPersonalAccessToken>(sdk.createPersonalToken({ body })),
  revokeToken: (id: number) => unwrapData<unknown>(sdk.revokePersonalToken({ path: { id } })),
  getSettings: (groups = '') => unwrapData<Record<string, unknown>>(sdk.getSettings(groups ? { query: { groups } } : undefined)),
  updateSettings: (body: Record<string, unknown>) => unwrapData<Record<string, unknown>>(sdk.updateSettings({ body: body as SettingsPatch })),
}

function uploadWithProgress<T>(url: string, body: FormData, onProgress?: (value: number) => void): Promise<T> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    const stamp = sessionStamp()
    xhr.open('POST', url)
    xhr.withCredentials = true
    const token = csrfToken()
    if (token) xhr.setRequestHeader('X-OneImg-CSRF', token)
    xhr.upload.onprogress = event => { if (event.lengthComputable) onProgress?.(Math.round(event.loaded / event.total * 100)) }
    xhr.onerror = xhr.ontimeout = () => reject(new TransportError('network'))
    xhr.onabort = () => reject(new TransportError('aborted'))
    xhr.onload = () => {
      let payload: unknown = null
      try { payload = JSON.parse(xhr.responseText || 'null') } catch { /* handled below by status */ }
      if (xhr.status === 401) reportUnauthorized(payload, stamp)
      if (xhr.status < 200 || xhr.status >= 300) {
        // A reverse proxy with a lower body limit than the app answers 413 without a problem body.
        if (!payload && xhr.status === 413) payload = { detail: '上传文件过大，超出服务器限制' }
        return reject(responseError(xhr.status, payload, xhr.getResponseHeader('Retry-After')))
      }
      if (!payload || typeof payload !== 'object' || !('data' in payload)) return reject(new TransportError('result_unknown'))
      resolve((payload as Envelope<T>).data)
    }
    xhr.send(body)
  })
}
