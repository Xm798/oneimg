import js from '@eslint/js'
import { defineConfig, globalIgnores } from 'eslint/config'
import vue from 'eslint-plugin-vue'
import tseslint from 'typescript-eslint'

const requestMessage = 'Use the api client in src/api/client.ts.'

export default defineConfig([
  globalIgnores(['dist', 'src/api/generated', 'test-results', 'playwright-report']),
  { linterOptions: { reportUnusedDisableDirectives: 'error' } },
  js.configs.recommended,
  tseslint.configs.recommended,
  vue.configs['flat/recommended'],
  {
    files: ['**/*.vue'],
    languageOptions: { parserOptions: { parser: tseslint.parser } },
    // Leaves out the core rules vue-tsc already covers, as the preset does for .ts files.
    rules: tseslint.configs.eslintRecommended.rules,
  },
  {
    files: ['*.{js,mjs}'],
    languageOptions: { globals: { __dirname: 'readonly', module: 'readonly' } },
  },
  { rules: vue.configs['no-layout-rules'].rules },
  {
    rules: {
      // Destructuring next to a rest element is how a key is left out of a copy.
      '@typescript-eslint/no-unused-vars': ['error', { ignoreRestSiblings: true }],
      // An optional prop is already typed as possibly undefined.
      'vue/require-default-prop': 'off',
    },
  },
  {
    // Route views are never used as tags, so they cannot clash with HTML elements.
    files: ['src/views/**'],
    rules: { 'vue/multi-word-component-names': 'off' },
  },
  {
    // The settings page shares one reactive draft with its tabs, which edit its fields in place.
    files: ['src/components/settings/Settings*Tab.vue'],
    rules: { 'vue/no-mutating-props': ['error', { shallowOnly: true }] },
  },
  {
    files: ['src/**'],
    ignores: ['src/api/client.ts'],
    rules: {
      // Requests made elsewhere would miss the CSRF header and the session-expiry handling.
      'no-restricted-globals': ['error', { name: 'fetch', message: requestMessage }],
      'no-restricted-properties': ['error', ...['window', 'self', 'globalThis'].map(object => ({ object, property: 'fetch', message: requestMessage }))],
    },
  },
])
