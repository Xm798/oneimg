import { ALL_CODES } from '@/components/users/permissions'

export const SUPER_ADMIN_ID = 1
export const ROLE_ADMIN = 1
export const ROLE_USER = 3

export const ROLE_OPTIONS = [
  { value: String(ROLE_USER), label: '普通用户' },
  { value: String(ROLE_ADMIN), label: '管理员' },
]

export interface PermissionSubject {
  readonly id?: number | string | null
  readonly ID?: number | string | null
  readonly role?: number | string | null
  readonly Role?: number | string | null
  readonly permission?: { readonly codes?: readonly string[]; readonly Codes?: readonly string[] } | null
  readonly Permission?: { readonly codes?: readonly string[]; readonly Codes?: readonly string[] } | null
}

export interface StoredUser {
  id?: number
  ID?: number
  username?: string
  avatar_url?: string | null
  role?: number
  Role?: number
  password_change_required?: boolean
  bootstrap_verification_required?: boolean
  permission?: { codes?: string[]; Codes?: string[]; bucket_ids?: number[] }
  Permission?: { codes?: string[]; Codes?: string[]; bucket_ids?: number[] }
}

export interface OwnedMedia {
  readonly user_id?: number | string | null
}

export const getStoredUser = (): StoredUser => {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem('userInfo') || '{}')
    return parsed && typeof parsed === 'object' ? (parsed as StoredUser) : {}
  } catch {
    return {}
  }
}

export const getPermissionCodes = (user: PermissionSubject | null | undefined): readonly string[] => {
  const permission = user?.permission || user?.Permission
  return permission?.codes || permission?.Codes || []
}

export const isSuperAdmin = (user: PermissionSubject | null | undefined): boolean => Number(user?.id ?? user?.ID) === SUPER_ADMIN_ID

/** Mirrors models.EffectiveCodes: "*" expands to every code and unknown codes grant nothing. */
export const effectiveCodes = (user: PermissionSubject | null | undefined): string[] => {
  if (isSuperAdmin(user)) return [...ALL_CODES]
  if (Number(user?.role ?? user?.Role) !== ROLE_ADMIN) return []
  const codes = getPermissionCodes(user)
  if (codes.includes('*')) return [...ALL_CODES]
  return ALL_CODES.filter(code => codes.includes(code))
}

export const hasPermission = (code: string, user: PermissionSubject | null | undefined): boolean => effectiveCodes(user).includes(code)

/** Mirrors models.Covers: plain users and admins holding a strict subset of the actor's codes. */
export const canManage = (target: PermissionSubject | null | undefined, user: PermissionSubject | null | undefined): boolean => {
  const targetId = Number(target?.id)
  if (targetId === SUPER_ADMIN_ID || targetId === Number(user?.id)) return false
  if (isSuperAdmin(user) || Number(target?.role) !== ROLE_ADMIN) return true
  const held = effectiveCodes(user)
  const codes = effectiveCodes(target)
  return codes.length < held.length && codes.every(code => held.includes(code))
}

export const hasAnyPermission = (codes: readonly string[], user: PermissionSubject | null | undefined): boolean => codes.some(code => hasPermission(code, user))

/** Mirrors services.CanAccessImage: the super admin's files are off limits to everyone else; managing other people's files requires the permission code. */
export const canManageImage = (image: OwnedMedia | null | undefined, permission: string, user: PermissionSubject | null | undefined): boolean => {
  if (!image) return false
  if (isSuperAdmin(user)) return true
  if (Number(image.user_id) === SUPER_ADMIN_ID) return false
  if (Number(image.user_id) === Number(user?.id)) return true
  return hasPermission(permission, user)
}
