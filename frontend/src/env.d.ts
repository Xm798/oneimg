/// <reference types="vite/client" />

declare module '*.js'

declare module 'vue-router' {
  interface RouteMeta {
    title?: string
    /** Opens without a login and renders in PublicLayout instead of the app shell. */
    public?: boolean
    /** Any one of these codes grants access. */
    permissions?: string[]
    /** The page sets its own padding and fills the content panel. */
    bleed?: boolean
    /** PublicLayout leaves out its brand, which AuthCard shows, and adds the background glow. */
    auth?: boolean
  }
}

export {}
