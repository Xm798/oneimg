import { spawnSync } from 'node:child_process'
import { mkdirSync, readdirSync, rmSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

const unitDir = path.dirname(fileURLToPath(import.meta.url))
const frontendDir = path.resolve(unitDir, '../..')
const outDir = path.join(frontendDir, 'node_modules/.cache/unit-tests')
const tscPath = path.join(frontendDir, 'node_modules/typescript/bin/tsc')
const loaderUrl = pathToFileURL(path.join(unitDir, 'esm-loader.mjs')).href

rmSync(outDir, { recursive: true, force: true })
mkdirSync(outDir, { recursive: true })

const compile = spawnSync(
  process.execPath,
  [tscPath, '-p', path.join(unitDir, 'tsconfig.json'), '--outDir', outDir],
  { cwd: frontendDir, stdio: 'inherit' },
)
if (compile.status !== 0) {
  process.exit(compile.status ?? 1)
}

writeFileSync(path.join(outDir, 'package.json'), '{"type":"module"}\n')

const compiledUnitDir = path.join(outDir, 'tests/unit')
const testFiles = readdirSync(compiledUnitDir)
  .filter(name => name.endsWith('.test.js'))
  .sort()
  .map(name => path.join(compiledUnitDir, name))

if (testFiles.length === 0) {
  console.error('No unit test files compiled.')
  process.exit(1)
}

const run = spawnSync(
  process.execPath,
  ['--import', loaderUrl, '--test', ...testFiles],
  { cwd: frontendDir, stdio: 'inherit' },
)
process.exit(run.status ?? 1)
