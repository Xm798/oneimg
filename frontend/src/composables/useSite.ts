import { reactive, readonly } from 'vue'
import { api, errorMessage } from '@/api/client.ts'
import { toast } from '@/components/ui/toast'

/** The default site title. Once an admin changes the title, the brand area and the footer still name OneImg. */
export const PRODUCT_NAME = 'OneImg'

export interface SiteConfig {
  title: string
  description: string
  keywords: string
  icp: string
  publicSecurity: string
  icon: string
}

const site = reactive<SiteConfig>({
  title: PRODUCT_NAME,
  description: '',
  keywords: '',
  icp: '',
  publicSecurity: '',
  icon: '',
})

const setMetaTag = (name: string, content: string) => {
  let tag = document.querySelector<HTMLMetaElement>(`meta[name="${name}"]`)
  if (!tag) {
    tag = document.createElement('meta')
    tag.name = name
    document.head.appendChild(tag)
  }
  if (content.trim()) tag.content = content.trim()
  else tag.removeAttribute('content')
}

const defaultFavicon = document.querySelector<HTMLLinkElement>('link[rel="icon"]')?.getAttribute('href') ?? ''
const applyFavicon = (value: string) => {
  const href = value || defaultFavicon
  if (!href) return
  let link = document.querySelector<HTMLLinkElement>('link[rel="icon"]')
  if (!link) {
    link = document.createElement('link')
    link.rel = 'icon'
    document.head.appendChild(link)
  }
  link.removeAttribute('type')
  link.href = href
}

const syncHead = () => {
  setMetaTag('description', site.description)
  setMetaTag('keywords', site.keywords)
  applyFavicon(site.icon)
}

let loading: Promise<void> | null = null

let failureNotified = false

/** Caches the first success. A failure keeps the defaults, retries on the next navigation and notifies once. */
export const loadSiteConfig = () => {
  loading ??= (async () => {
    try {
      const data = (await api.getPublicConfig()).site as Record<string, string> | undefined
      if (!data) throw new Error('public config has no site data')
      Object.assign(site, {
        title: data.title || site.title,
        description: data.description || '',
        keywords: data.keywords || '',
        icp: data.icp || '',
        publicSecurity: data.public_security || '',
        icon: data.icon || '',
      })
      syncHead()
    } catch (error) {
      loading = null
      console.error('获取站点信息失败:', error)
      if (!failureNotified) toast.error(errorMessage(error, '获取站点信息失败'))
      failureNotified = true
    }
  })()
  return loading
}

/** Applies saved settings to the page without a reload. */
export const applySiteConfig = (patch: Partial<SiteConfig>) => {
  Object.assign(site, patch)
  if (!site.title.trim()) site.title = PRODUCT_NAME
  syncHead()
}

export const useSite = () => readonly(site)
