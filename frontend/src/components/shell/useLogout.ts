import { ref } from 'vue'
import { useRouter } from 'vue-router'
import { api, ApiError } from '@/api/client.ts'
import { confirm } from '@/components/ui/confirm'
import { toast } from '@/components/ui/toast'
import { clearSession } from '@/composables/useSession'
import { hasPendingUploads } from '@/composables/useUploadQueue'

export const useLogout = () => {
  const router = useRouter()
  const pending = ref(false)

  const logout = async () => {
    if (pending.value) return
    // 退出后上传队列会清空
    if (hasPendingUploads() && !await confirm({
      title: '退出登录？',
      description: '待上传列表里还有文件，退出后会清空，正在上传的文件可能没有保存。',
      danger: true,
      confirmText: '退出登录',
    })) return
    pending.value = true
    try {
      await api.logout().catch(error => {
        // 401 means the session has already ended.
        if (!(error instanceof ApiError && error.problem.status === 401)) throw error
      })
      clearSession()
      toast.success('已退出登录')
      await router.push('/login')
    } catch {
      toast.error('退出登录失败，请稍后重试')
    } finally {
      pending.value = false
    }
  }

  return { logout, pending }
}
