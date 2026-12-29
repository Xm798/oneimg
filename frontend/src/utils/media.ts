export type MediaRecord = {
  mime_type?: string
  url?: string
  thumbnail?: string
  poster?: string
  is_animated?: boolean
  width?: number
  height?: number
  file_name?: string
  original_file_name?: string
}
export function safeMediaURL(value: unknown): string {
  if (typeof value !== 'string' || !value.trim() || value.trim().startsWith('//')) return ''
  try {
    const url = new URL(value, window.location.origin + '/')
    if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password) return ''
    return url.href
  } catch { return '' }
}
export function safeDownloadName(value: string): string {
  // eslint-disable-next-line no-control-regex -- control characters are replaced on purpose
  return (value || 'file').replace(/[\u0000-\u001f\u007f-\u009f\u200e\u200f\u202a-\u202e\u2066-\u2069/\\:"'<>|?#*]/g, '-').slice(0, 120).replace(/^[ .]+|[ .]+$/g, '') || 'file'
}
export const mediaName = (media: MediaRecord) => media.original_file_name || media.file_name || '文件'
export const previewURL = (media: MediaRecord) => media.thumbnail || media.poster || media.url || ''
export const isVideo = (media: MediaRecord) => ['video/mp4', 'video/webm'].includes(String(media?.mime_type || '').split(';')[0].trim().toLowerCase())
export const fileVideoMime = (file: File) => {
  const ext = file.name.split('.').pop()?.toLowerCase()
  return ext === 'mp4' ? 'video/mp4' : ext === 'webm' ? 'video/webm' : ''
}
const html = (value: string) => value.replace(/[&<>"']/g, char => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[char]!))
const markdown = (value: string) => value.replace(/[\\`*_{}[\]()<>!]/g, '\\$&').replace(/[\r\n]/g, ' ')
export function mediaLink(media: MediaRecord, format: string, url = media.url || ''): string {
  const name = mediaName(media)
  const video = isVideo(media)
  if (format === 'html' || format === 'gif') {
    if (video) return `<video src="${html(url)}" ${format === 'gif' ? 'autoplay loop muted' : 'controls'} playsinline></video>`
    const poster = format === 'gif' ? safeMediaURL(media.poster) : ''
    if (poster) {
      const dims = media.width && media.height ? ` width="${media.width}" height="${media.height}"` : ''
      return `<img src="${html(poster)}" data-animated-src="${html(url)}"${dims} alt="${html(name)}">`
    }
    return `<img src="${html(url)}" alt="${html(name)}">`
  }
  if (format === 'markdown') {
    const destination = url.replace(/[<>\s\\]/g, char => encodeURIComponent(char))
    return `${video ? '' : '!'}[${markdown(name)}](${/[()]/.test(destination) ? `<${destination}>` : destination})`
  }
  if (format === 'bbcode') return video ? `[url=${url}]${name}[/url]` : `[img]${url}[/img]`
  return url
}
export async function copyMediaText(value: string) {
  try { await navigator.clipboard.writeText(value); return } catch { /* HTTP deployments */ }
  const input = document.createElement('textarea')
  input.value = value; input.style.position = 'fixed'; input.style.opacity = '0'
  document.body.append(input); input.select()
  try { if (!document.execCommand('copy')) throw new Error('复制失败，请手动复制') } finally { input.remove() }
}
