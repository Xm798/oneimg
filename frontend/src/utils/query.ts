import type { LocationQuery } from 'vue-router'

export const first = (value: LocationQuery[string]) => (Array.isArray(value) ? value[0] : value) ?? ''
export const positiveInt = (value: string) => { const n = Number(value); return Number.isInteger(n) && n > 0 ? n : null }
