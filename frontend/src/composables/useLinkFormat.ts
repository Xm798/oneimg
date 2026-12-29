import { ref, watch } from 'vue'
import { readChoice, writeStorage } from '@/utils/storage'

export type LinkFormat = 'url' | 'markdown' | 'html' | 'bbcode' | 'gif'

/** The gif format applies to videos and animations with a poster; other images fall back to plain HTML. */
export const LINK_FORMATS: { value: LinkFormat; label: string }[] = [
  { value: 'url', label: 'URL' },
  { value: 'markdown', label: 'Markdown' },
  { value: 'html', label: 'HTML' },
  { value: 'bbcode', label: 'BBCode' },
  { value: 'gif', label: '动图式 HTML' },
]

const STORAGE_KEY = 'link-format'

export const linkFormatLabel = (format: string) => LINK_FORMATS.find(item => item.value === format)?.label ?? 'URL'

// 上次选择的链接格式在各页面之间共用，并记在浏览器里
const format = ref<LinkFormat>(readChoice(STORAGE_KEY, LINK_FORMATS.map(item => item.value), 'url'))
watch(format, value => writeStorage(STORAGE_KEY, value))

export const useLinkFormat = () => format
