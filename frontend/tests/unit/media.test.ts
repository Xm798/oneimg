import assert from 'node:assert/strict'
import { after, before, describe, it } from 'node:test'
import { mediaLink, previewURL } from '../../src/utils/media'

const scope = globalThis as { window?: unknown }

describe('mediaLink', () => {
  before(() => { scope.window = { location: { origin: 'https://images.example.com' } } })
  after(() => { delete scope.window })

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
    assert.equal(
      link,
      '<img src="https://cdn.example.com/2026/12/scene-abc.poster.webp" data-animated-src="https://cdn.example.com/2026/12/scene-abc.webp" width="924" height="518" alt="雨中场景.webp">',
    )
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
    assert.equal(animatedHTML, '<img src="https://cdn.example.com/2026/12/scene-abc.webp" alt="scene.webp">')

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
    assert.equal(staticGif, '<img src="https://cdn.example.com/2026/12/still.webp" alt="still.webp">')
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
    assert.equal(unsafePoster, '<img src="https://cdn.example.com/a.gif" alt="a.gif">')

    const videoGif = mediaLink(
      {
        mime_type: 'video/mp4',
        url: 'https://cdn.example.com/clip.mp4',
        original_file_name: 'clip.mp4',
      },
      'gif',
    )
    assert.equal(videoGif, '<video src="https://cdn.example.com/clip.mp4" autoplay loop muted playsinline></video>')
  })
})

describe('previewURL', () => {
  it('falls back from thumbnail to poster to the original', () => {
    assert.equal(previewURL({ thumbnail: 't', poster: 'p', url: 'u' }), 't')
    assert.equal(previewURL({ thumbnail: '', poster: 'p', url: 'u' }), 'p')
    assert.equal(previewURL({ thumbnail: '', poster: '', url: 'u' }), 'u')
    assert.equal(previewURL({}), '')
  })
})
