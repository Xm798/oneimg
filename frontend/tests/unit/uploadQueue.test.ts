import { beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { makeUser, ok, storeUser, stubApi } from './support'

const uploadOptions = {
  allowed_types: ['image/png'],
  max_file_size: 10,
  video_upload_enabled: false,
  max_files: 3,
  default_storage: 2,
  storage_buckets: [{ id: 1, name: 'local', type: 'local' }, { id: 2, name: 's3', type: 's3' }],
}

const png = (name: string, body = 'x') => new File([body], name, { type: 'image/png', lastModified: 1 })

const load = async () => {
  storeUser(makeUser())
  const queue = await import('../../src/composables/useUploadQueue')
  const { api } = await import('../../src/api/client')
  const session = await import('../../src/composables/useSession')
  return { ...queue, ...queue.useUploadQueue(), api, session }
}

beforeEach(() => {
  vi.resetModules()
  localStorage.clear()
  stubApi({ 'GET /upload-options': ok(uploadOptions) })
})

describe('adding files', () => {
  it('lists files the site does not accept with the reason and never uploads them', async () => {
    const { addFiles, items, queued } = await load()
    await addFiles([
      png('fine.png'),
      png('large.png', 'x'.repeat(11)),
      new File(['x'], 'photo.jpg', { type: 'image/jpeg' }),
      new File(['x'], 'drawing.svg', { type: 'image/svg+xml' }),
      new File(['x'], 'clip.mp4', { type: 'video/mp4' }),
    ])
    expect(queued.value.map(item => item.name)).toEqual(['fine.png'])
    expect(items.value.slice(1).map(item => [item.status, item.retryable, item.error])).toEqual([
      ['failed', false, '超过图片 10 B 上限'],
      ['failed', false, '不允许的类型 image/jpeg'],
      ['failed', false, '不支持 SVG（可能包含脚本）'],
      ['failed', false, '站点未开启视频上传'],
    ])
  })

  it('accepts a file of exactly the maximum size', async () => {
    const { addFiles, queued } = await load()
    await addFiles([png('limit.png', 'x'.repeat(10))])
    expect(queued.value).toHaveLength(1)
  })

  it('uploads at once when automatic upload is on', async () => {
    const { addFiles, autoStart, items, api } = await load()
    const upload = vi.spyOn(api, 'uploadImages').mockResolvedValue({ files: [{ success: true, image: { id: 5 } }] } as never)
    await addFiles([png('a.png')])
    expect(upload).not.toHaveBeenCalled()
    autoStart.value = true
    await addFiles([png('b.png')])
    await vi.waitFor(() => expect(items.value.map(item => item.status)).toContain('done'))
    expect(upload).toHaveBeenCalledOnce()
  })

  it('releases the preview when a file leaves the list', async () => {
    vi.spyOn(URL, 'createObjectURL').mockImplementation(file => `blob:${(file as File).name}`)
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const { addFiles, removeItem, clearItems, items } = await load()
    await addFiles([png('a.png'), png('b.png')])
    removeItem(items.value[0]!)
    expect(revoke.mock.calls).toEqual([['blob:a.png']])
    clearItems()
    expect(revoke.mock.calls).toEqual([['blob:a.png'], ['blob:b.png']])
  })

  it('skips files already waiting and stops at the batch limit', async () => {
    const { addFiles, queued } = await load()
    await addFiles([png('1.png'), png('1.png'), png('2.png')])
    await addFiles([png('2.png'), png('3.png'), png('4.png')])
    expect(queued.value.map(item => item.name)).toEqual(['1.png', '2.png', '3.png'])
  })

  it('replaces a storage that is no longer offered with the default one', async () => {
    localStorage.setItem('currentBucket', '9')
    const { loadUploadOptions, bucketId } = await load()
    await loadUploadOptions()
    expect(bucketId.value).toBe(2)
  })
})

describe('uploading', () => {
  it('reports each file of the batch and lets only the failed one be retried', async () => {
    const { addFiles, startUpload, retryItem, items, tagIds, completedBatches, api } = await load()
    const upload = vi.spyOn(api, 'uploadImages').mockResolvedValue({
      files: [
        { success: true, duplicate: true, image: { id: 5 } },
        { success: false, error: { detail: 'storage is full' } },
      ],
    } as never)
    tagIds.value = [4]
    await addFiles([png('a.png'), png('b.png')])
    await startUpload()

    const form = upload.mock.calls[0]![0]
    expect(form.getAll('images').map(file => (file as File).name)).toEqual(['a.png', 'b.png'])
    expect(form.get('bucket_id')).toBe('2')
    expect(form.getAll('tag_ids')).toEqual(['4'])
    const [first, second] = items.value
    expect(first).toMatchObject({ status: 'done', duplicate: true, image: { id: 5 } })
    expect(second).toMatchObject({ status: 'failed', error: 'storage is full', retryable: true })
    expect(completedBatches.value).toBe(1)

    retryItem(first!)
    retryItem(second!)
    expect(items.value.map(item => item.status)).toEqual(['done', 'queued'])
  })

  it('fails the whole batch and reloads the storages when the server rejects it', async () => {
    const requests = stubApi({ 'GET /upload-options': ok(uploadOptions) })
    const { addFiles, startUpload, items, api } = await load()
    const { ApiError } = await import('../../src/api/client')
    vi.spyOn(api, 'uploadImages').mockRejectedValue(new ApiError({ status: 409, detail: 'storage is disabled' } as never))
    await addFiles([png('a.png'), png('b.png')])
    await startUpload()
    expect(items.value.map(item => [item.status, item.error, item.retryable])).toEqual([
      ['failed', 'storage is disabled', true],
      ['failed', 'storage is disabled', true],
    ])
    await vi.waitFor(() => expect(requests).toEqual(['GET /upload-options', 'GET /upload-options']))
  })

  it('keeps a file in the list while it uploads', async () => {
    const { addFiles, startUpload, removeItem, clearItems, items, api } = await load()
    vi.spyOn(api, 'uploadImages').mockReturnValue(new Promise(() => {}))
    await addFiles([png('a.png')])
    void startUpload()
    removeItem(items.value[0]!)
    clearItems()
    expect(items.value.map(item => item.status)).toEqual(['uploading'])
  })

  it('drops the queue when another account takes over', async () => {
    const { addFiles, items, session } = await load()
    await addFiles([png('a.png')])
    session.setSessionUser(makeUser({ id: 8, username: 'bob' }))
    await nextTick()
    expect(items.value).toEqual([])
  })

  it('drops the queue and a pending result when the session ends', async () => {
    const { addFiles, startUpload, items, tagIds, completedBatches, api, session } = await load()
    let finish!: (value: never) => void
    vi.spyOn(api, 'uploadImages').mockReturnValue(new Promise(resolve => { finish = resolve }))
    await addFiles([png('a.png')])
    tagIds.value = [4]
    const uploading = startUpload()
    session.clearSession()
    await nextTick()
    finish({ files: [{ success: true, image: { id: 5 } }] } as never)
    await uploading
    expect(items.value).toEqual([])
    expect(tagIds.value).toEqual([])
    expect(completedBatches.value).toBe(0)
  })
})
