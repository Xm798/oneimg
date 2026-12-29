import { readonly, ref } from 'vue'
import { api, type TagUsage } from '@/api/client.ts'
import { readStorage, writeStorage } from '@/utils/storage'

const TAG_COLORS = ['#10a064', '#3b82f6', '#f59e0b', '#ec7598', '#8b5cf6', '#14b8a6', '#ef4444']
const RECENT_KEY = 'recent-tags'
const RECENT_LIMIT = 5
/** Counted in characters after trimming, as in validateTagName on the server. */
export const TAG_NAME_MAX = 10

/** Derived from the name; the server stores no color. */
export const tagColor = (name: string) => {
  let hash = 0
  for (const char of name) hash = (hash * 31 + char.charCodeAt(0)) | 0
  return TAG_COLORS[Math.abs(hash) % TAG_COLORS.length]
}

/** Empty when the name is valid. */
export const tagNameError = (name: string) => {
  const length = [...name.trim()].length
  if (!length) return '请输入标签名称'
  if (length > TAG_NAME_MAX) return `标签名称最多 ${TAG_NAME_MAX} 个字符`
  return ''
}

// count covers the files the user can see: all files for admins, their own for plain users.
const tags = ref<TagUsage[]>([])
const loaded = ref(false)
let loading: Promise<void> | null = null

const readRecent = (): number[] => {
  try {
    const value = JSON.parse(readStorage(RECENT_KEY) || '[]')
    return Array.isArray(value) ? value.filter(id => Number.isInteger(id)).slice(0, RECENT_LIMIT) : []
  } catch {
    return []
  }
}
const recentIds = ref<number[]>(readRecent())
const saveRecent = () => writeStorage(RECENT_KEY, JSON.stringify(recentIds.value))

/** Cached after the first success; force requests the list again. */
export const loadTags = (force = false) => {
  if (force) loading = null
  loading ??= api.listTags()
    .then(list => {
      tags.value = Array.isArray(list) ? list : []
      loaded.value = true
    })
    .catch(error => {
      loading = null
      throw error
    })
  return loading
}

/** Best effort: a failure keeps the counts already shown. */
export const refreshTags = () => { void loadTags(true).catch(() => undefined) }

export const markTagUsed = (id: number) => {
  recentIds.value = [id, ...recentIds.value.filter(item => item !== id)].slice(0, RECENT_LIMIT)
  saveRecent()
}

/** Requires tag:create. */
export const createTag = async (name: string) => {
  const tag = await api.createTag(name.trim())
  if (!tags.value.some(item => item.id === tag.id)) tags.value = [...tags.value, { ...tag, count: 0 }]
  return tag
}

/** Requires tag:update. */
export const renameTag = async (id: number, name: string) => {
  const tag = await api.updateTag(id, name.trim())
  tags.value = tags.value.map(item => item.id === id ? { ...item, name: tag.name } : item)
  return tag
}

/** Requires tag:delete. */
export const deleteTag = async (id: number) => {
  await api.deleteTag(id)
  tags.value = tags.value.filter(item => item.id !== id)
  if (recentIds.value.includes(id)) {
    recentIds.value = recentIds.value.filter(item => item !== id)
    saveRecent()
  }
}

export const byTagName = (a: TagUsage, b: TagUsage) => a.name.localeCompare(b.name, 'zh')
export const byTagUsage = (a: TagUsage, b: TagUsage) => b.count - a.count || byTagName(a, b)

export const tagById = (id: number) => tags.value.find(tag => tag.id === id)

export const useTags = () => ({ tags: readonly(tags), loaded: readonly(loaded), recentIds: readonly(recentIds) })
