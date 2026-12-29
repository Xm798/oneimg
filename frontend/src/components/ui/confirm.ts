import { reactive } from 'vue'

export interface ConfirmOptions {
  title: string
  description?: string
  /** Consequences, listed below the description. */
  points?: string[]
  /** Remix Icon class; the default depends on danger. */
  icon?: string
  danger?: boolean
  confirmText?: string
  cancelText?: string
  /** Text to type before confirming, for irreversible actions. */
  requireText?: string
}

interface ConfirmState {
  open: boolean
  options: ConfirmOptions | null
  resolve: ((value: boolean) => void) | null
}

export const confirmState = reactive<ConfirmState>({ open: false, options: null, resolve: null })

/** Resolves to false when cancelled or when another confirm() replaces the dialog. */
export function confirm(options: ConfirmOptions): Promise<boolean> {
  confirmState.resolve?.(false)
  return new Promise(resolve => {
    confirmState.options = options
    confirmState.resolve = resolve
    confirmState.open = true
  })
}

export function settleConfirm(value: boolean) {
  const resolve = confirmState.resolve
  confirmState.resolve = null
  confirmState.open = false
  resolve?.(value)
}
