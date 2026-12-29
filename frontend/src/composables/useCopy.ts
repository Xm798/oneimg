import { toast } from '@/components/ui/toast'
import { copyMediaText } from '@/utils/media'

/** Resolves to whether the text reached the clipboard. */
export const copyWithToast = async (text: string, message: string): Promise<boolean> => {
  try {
    await copyMediaText(text)
  } catch {
    toast.error('复制失败，请手动复制')
    return false
  }
  toast.success(message)
  return true
}
