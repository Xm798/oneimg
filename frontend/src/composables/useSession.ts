import { computed, readonly, ref, type DeepReadonly } from 'vue'
import { endSession, type User } from '@/api/client.ts'
import { getStoredUser, hasAnyPermission, isSuperAdmin, ROLE_ADMIN } from '@/utils/permissions.ts'

export interface SessionUser {
  id?: number
  username?: string
  avatar_url?: string | null
  role?: number
  password_change_required?: boolean
  bootstrap_verification_required?: boolean
  permission?: { codes?: string[]; bucket_ids?: number[] }
}

const STORAGE_KEY = 'userInfo'

// Reactive copy of the session user in localStorage.
const user = ref<SessionUser>(getStoredUser())

export const toSessionUser = (value: User): SessionUser => ({
  id: value.id,
  username: value.username,
  avatar_url: value.avatar_url ?? null,
  role: value.role,
  permission: value.permission || { codes: [], bucket_ids: [] },
  password_change_required: value.password_change_required,
  bootstrap_verification_required: value.bootstrap_verification_required,
})

export const setSessionUser = (value: SessionUser) => {
  user.value = value
  localStorage.setItem(STORAGE_KEY, JSON.stringify(value))
}

export const clearSession = () => {
  endSession()
  user.value = {}
  localStorage.removeItem(STORAGE_KEY)
}

/** Any one of the codes grants access. Until its password is changed, an account can only open the account page. */
export const canAccessRoute = (routeName: string | undefined, permissions: readonly string[] | undefined, value: DeepReadonly<SessionUser>) => {
  if (value.password_change_required) return routeName === 'Account'
  if (!permissions?.length) return true
  return Number(value.role) === ROLE_ADMIN && hasAnyPermission(permissions, value)
}

export const useSession = () => {
  const isAdmin = computed(() => Number(user.value.role) === ROLE_ADMIN)
  const roleLabel = computed(() => {
    if (isSuperAdmin(user.value)) return '超级管理员'
    return isAdmin.value ? '管理员' : '普通用户'
  })
  const mustChangePassword = computed(() => !!user.value.password_change_required)
  return { user: readonly(user), isAdmin, roleLabel, mustChangePassword }
}
