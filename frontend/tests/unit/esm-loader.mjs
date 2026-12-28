import * as nodeModule from 'node:module'

if (typeof nodeModule.registerHooks === 'function') {
  nodeModule.registerHooks({
    resolve(specifier, context, nextResolve) {
      try {
        return nextResolve(specifier, context)
      } catch (error) {
        const isRelative = specifier.startsWith('./') || specifier.startsWith('../')
        if (!isRelative || !context.parentURL?.startsWith('file:')) {
          throw error
        }
        const code = error && typeof error === 'object' ? error.code : undefined
        if (code !== 'ERR_MODULE_NOT_FOUND' && code !== 'ERR_UNSUPPORTED_DIR_IMPORT') {
          throw error
        }
        for (const candidate of [`${specifier}.js`, `${specifier}/index.js`]) {
          try {
            return nextResolve(candidate, context)
          } catch {
            // Try next candidate
          }
        }
        throw error
      }
    },
  })
} else {
  nodeModule.register('./esm-hooks.mjs', import.meta.url)
}
