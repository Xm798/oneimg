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

// 登录信息仍存在 localStorage 的 userInfo 里（旧页面直接读取它），这里额外保留一份响应式副本给外壳使用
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

/** 登录成功后，以及路由守卫每次校验 /me 之后调用 */
export const setSessionUser = (value: SessionUser) => {
  user.value = value
  localStorage.setItem(STORAGE_KEY, JSON.stringify(value))
}

export const clearSession = () => {
  endSession()
  user.value = {}
  localStorage.removeItem(STORAGE_KEY)
}

/**
 * 页面权限：带 permissions 的页面只对拥有其中任一权限码的管理员开放；
 * 需要改密的账户只能进入账户设置。
 */
export const canAccessRoute = (routeName: string | undefined, permissions: readonly string[] | undefined, value: DeepReadonly<SessionUser>) => {
  if (value.password_change_required) return routeName === 'Account'
  if (!permissions?.length) return true
  return Number(value.role) === ROLE_ADMIN && hasAnyPermission(permissions, value)
}

export const useSession = () => {
  const roleLabel = computed(() => {
    if (isSuperAdmin(user.value)) return '超级管理员'
    return Number(user.value.role) === ROLE_ADMIN ? '管理员' : '普通用户'
  })
  const mustChangePassword = computed(() => !!user.value.password_change_required)
  return { user: readonly(user), roleLabel, mustChangePassword }
}
