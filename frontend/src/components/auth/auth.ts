/** 用户在系统弹窗里取消、超时或换了设备时不提示错误 */
export const isPasskeyCancellation = (error: unknown) => {
  const value = error as { name?: string; code?: string; cause?: { name?: string } } | null
  const name = value?.cause?.name || value?.name
  return name === 'NotAllowedError' || name === 'AbortError' || value?.code === 'ERROR_CEREMONY_ABORTED'
}

/**
 * Same-origin address to open after login. Browsers drop tabs and newlines and
 * read "\" as "/", so only the URL parser can tell where a value leads. The
 * result is absolute because a normalized path may itself start with "//".
 */
export const safeRedirect = (value: unknown) => {
  if (typeof value !== 'string' || !value.startsWith('/')) return '/'
  let url: URL
  try {
    url = new URL(value, window.location.origin)
  } catch {
    return '/'
  }
  if (url.origin !== window.location.origin) return '/'
  if (url.pathname.startsWith('/login') || url.pathname.startsWith('/register')) return '/'
  return url.href
}

/** Mirrors the backend limit, which counts characters rather than UTF-16 units. */
export const usernameError = (value: string) => {
  const length = [...value.trim()].length
  if (!length) return '请填写用户名'
  return length < 3 || length > 50 ? '用户名需要 3–50 个字符' : ''
}

/** 后端按字节计算密码长度（中文等字符占 3 个字节） */
export const passwordError = (value: string) => {
  if (!value) return '请填写密码'
  const bytes = new TextEncoder().encode(value).length
  return bytes < 6 || bytes > 72 ? '密码需要 6–72 个字节（中文等每字按 3 个字节计）' : ''
}
