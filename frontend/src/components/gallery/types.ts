import type { ListImagesQuery } from '@/api/client.ts'

export type MediaKind = 'all' | 'image' | 'video'
export type UploaderRole = 'all' | 'admin' | 'user'
export type GallerySort = 'new' | 'old' | 'big' | 'name'

export interface GalleryFilter {
  type: MediaKind
  /** Matches files with any of these tags. */
  tags: number[]
  untagged: boolean
  storage: number | null
  role: UploaderRole
  q: string
  sort: GallerySort
}

/** From /image-storages: storages that hold files visible to the user, including disabled ones. */
export interface MediaStorage {
  id: number
  name: string
  type: string
  disabled: boolean
}

export const SORT_OPTIONS: { value: GallerySort; label: string; sort: ListImagesQuery['sort']; order: ListImagesQuery['order'] }[] = [
  { value: 'new', label: '最新上传', sort: 'created_at', order: 'desc' },
  { value: 'old', label: '最早上传', sort: 'created_at', order: 'asc' },
  { value: 'big', label: '体积最大', sort: 'file_size', order: 'desc' },
  { value: 'name', label: '文件名', sort: 'filename', order: 'asc' },
]
