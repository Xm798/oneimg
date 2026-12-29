// @vitest-environment node
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mediaLink, previewURL } from '../../src/utils/media'

describe('mediaLink', () => {
  beforeEach(() => { vi.stubGlobal('window', { location: { origin: 'https://images.example.com' } }) })

  it('outputs poster + data-animated-src img tag for animated images with poster in gif format', () => {
    const link = mediaLink(
      {
        mime_type: 'image/webp',
        url: 'https://cdn.example.com/2026/12/scene-abc.webp',
        poster: 'https://cdn.example.com/2026/12/scene-abc.poster.webp',
        is_animated: true,
        width: 924,
        height: 518,
        original_file_name: '雨中场景.webp',
      },
      'gif',
    )
    expect(link).toBe('<img src="https://cdn.example.com/2026/12/scene-abc.poster.webp" data-animated-src="https://cdn.example.com/2026/12/scene-abc.webp" width="924" height="518" alt="雨中场景.webp">')
  })

  it('uses standard img tag for animated images in html format and for static images in gif format', () => {
    const animatedHTML = mediaLink(
      {
        mime_type: 'image/webp',
        url: 'https://cdn.example.com/2026/12/scene-abc.webp',
        poster: 'https://cdn.example.com/2026/12/scene-abc.poster.webp',
        is_animated: true,
        original_file_name: 'scene.webp',
      },
      'html',
    )
    expect(animatedHTML).toBe('<img src="https://cdn.example.com/2026/12/scene-abc.webp" alt="scene.webp">')

    const staticGif = mediaLink(
      {
        mime_type: 'image/webp',
        url: 'https://cdn.example.com/2026/12/still.webp',
        poster: '',
        is_animated: false,
        original_file_name: 'still.webp',
      },
      'gif',
    )
    expect(staticGif).toBe('<img src="https://cdn.example.com/2026/12/still.webp" alt="still.webp">')
  })

  it('ignores unsafe poster URLs and preserves video gif format', () => {
    const unsafePoster = mediaLink(
      {
        mime_type: 'image/gif',
        url: 'https://cdn.example.com/a.gif',
        poster: 'javascript:alert(1)',
        is_animated: true,
        original_file_name: 'a.gif',
      },
      'gif',
    )
    expect(unsafePoster).toBe('<img src="https://cdn.example.com/a.gif" alt="a.gif">')

    const videoGif = mediaLink(
      {
        mime_type: 'video/mp4',
        url: 'https://cdn.example.com/clip.mp4',
        original_file_name: 'clip.mp4',
      },
      'gif',
    )
    expect(videoGif).toBe('<video src="https://cdn.example.com/clip.mp4" autoplay loop muted playsinline></video>')
  })
})

describe('previewURL', () => {
  it('falls back from thumbnail to poster to the original', () => {
    expect(previewURL({ thumbnail: 't', poster: 'p', url: 'u' })).toBe('t')
    expect(previewURL({ thumbnail: '', poster: 'p', url: 'u' })).toBe('p')
    expect(previewURL({ thumbnail: '', poster: '', url: 'u' })).toBe('u')
    expect(previewURL({})).toBe('')
  })
})
