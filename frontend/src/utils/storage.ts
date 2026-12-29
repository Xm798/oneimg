// Browser storage can be blocked (e.g. private mode): reads then yield null and writes are dropped.
export const readStorage = (key: string) => {
  try { return localStorage.getItem(key) } catch { return null }
}

export const writeStorage = (key: string, value: string) => {
  try { localStorage.setItem(key, value) } catch { /* the value lasts for this visit only */ }
}

export const readChoice = <T extends string>(key: string, allowed: readonly T[], fallback: T): T => {
  const saved = readStorage(key)
  return allowed.find(value => value === saved) ?? fallback
}
