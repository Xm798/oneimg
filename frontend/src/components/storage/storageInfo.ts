import type { StorageBucket } from '@/api/client.ts'

/** default is the built-in local storage; the others are remote and can be added. */
export type StorageType = 'default' | 's3' | 'r2' | 'b2' | 'ftp' | 'webdav'
export const REMOTE_TYPES: StorageType[] = ['r2', 's3', 'b2', 'ftp', 'webdav']

export const TYPE_LABELS: Record<string, string> = {
  default: '本地', s3: 'S3', r2: 'R2', b2: 'B2', ftp: 'FTP', webdav: 'WebDAV',
}
const TYPE_DESCRIPTIONS: Record<string, string> = {
  default: '服务器磁盘', s3: 'S3 兼容存储', r2: 'Cloudflare R2', b2: 'Backblaze B2', ftp: 'FTP', webdav: 'WebDAV',
}

/** Mirrors publicurl.SupportsStorage. */
export const supportsDirectDomain = (type: string) => type === 's3' || type === 'r2' || type === 'b2'

const text = (value: unknown) => (typeof value === 'string' ? value.trim() : '')

/** Contains no secrets. */
export const storageLocation = (storage: StorageBucket) => {
  const config = storage.config ?? {}
  const type = storage.type
  let place = ''
  if (type === 'default') place = 'uploads 目录'
  else if (type === 's3' || type === 'r2' || type === 'b2') {
    const endpoint = text(config[`${type}_endpoint`])
    let host = endpoint
    try { host = new URL(endpoint).host || endpoint } catch { /* not a full URL: shown as entered */ }
    place = [host, text(config[`${type}_bucket`])].filter(Boolean).join(' / ')
  } else if (type === 'ftp') {
    const port = Number(config.ftp_port) || 21
    place = text(config.ftp_host) + (port !== 21 ? `:${port}` : '')
  } else if (type === 'webdav') place = text(config.webdav_url)
  return [TYPE_DESCRIPTIONS[type] ?? type, place].filter(Boolean).join(' · ')
}

/** Adds https:// when the scheme is missing and drops trailing slashes, as publicurl.NormalizeDomain does. */
export const normalizeDomain = (value: string) => {
  let domain = value.trim()
  if (!domain) return ''
  if (!domain.includes('://')) domain = `https://${domain}`
  return domain.replace(/\/+$/, '')
}

/** Empty when the domain is valid or left blank. */
export const domainError = (value: string) => {
  const domain = normalizeDomain(value)
  if (!domain) return ''
  let url: URL
  try { url = new URL(domain) } catch { return '域名格式不正确' }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return '只支持 http 或 https'
  if (!url.hostname) return '缺少主机名'
  if (url.search || url.hash || /[?#]/.test(domain)) return '不能包含查询参数或锚点'
  return ''
}

export interface StorageAccess {
  /** The browser loads files from the domain, bypassing OneImg. */
  direct: boolean
  domain: string
  /** Local CDN links leave out the /uploads prefix. */
  stripUploads: boolean
}

/** Local storage uses the CDN domain and S3 / R2 / B2 their own public domain; FTP and WebDAV always go through OneImg. */
export const storageAccess = (storage: StorageBucket, cdnDomain: string): StorageAccess => {
  if (storage.type === 'default') {
    const domain = normalizeDomain(cdnDomain)
    return { direct: !!domain, domain, stripUploads: !!domain }
  }
  if (supportsDirectDomain(storage.type)) {
    const domain = normalizeDomain(text(storage.config?.public_domain))
    return { direct: !!domain, domain, stripUploads: false }
  }
  return { direct: false, domain: '', stripUploads: false }
}

const SAMPLE_PATH = '/uploads/2026/10/k3j9x2ab.webp'

/** The real directory depends on the storage path setting. */
export const sampleUrl = (access: Pick<StorageAccess, 'domain' | 'stripUploads'>) => {
  if (!access.domain) return `${window.location.origin}${SAMPLE_PATH}`
  return access.domain + (access.stripUploads ? SAMPLE_PATH.slice('/uploads'.length) : SAMPLE_PATH)
}
