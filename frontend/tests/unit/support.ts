import { vi } from 'vitest'
import type { User } from '../../src/api/client'

type Handler = () => Response | Promise<Response>

export const ok = (data: unknown) => () => Response.json({ data })

export const problem = (status: number, code: string) => () =>
  Response.json({ type: 'about:blank', title: 'Error', status, code, detail: code }, { status, headers: { 'Content-Type': 'application/problem+json' } })

/** Answers API requests by "METHOD /path" and returns the list of requests made so far. */
export const stubApi = (handlers: Record<string, Handler>) => {
  const requests: string[] = []
  vi.stubGlobal('fetch', async (request: Request) => {
    const key = `${request.method} ${new URL(request.url).pathname.replace('/api/v1', '')}`
    requests.push(key)
    const handler = handlers[key]
    if (!handler) throw new TypeError(`No stub for ${key}`)
    return handler()
  })
  return requests
}

export const makeUser = (overrides: Partial<User> = {}): User => ({
  id: 7,
  username: 'alice',
  avatar_url: null,
  role: 3,
  permission: { codes: [], bucket_ids: [] },
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
  password_change_required: false,
  bootstrap_verification_required: false,
  ...overrides,
})

export const storeUser = (user: User) => localStorage.setItem('userInfo', JSON.stringify(user))
