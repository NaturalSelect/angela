import { execFileSync } from 'node:child_process'
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const root = execFileSync('go', ['env', 'GOROOT'], { encoding: 'utf8' }).trim()
mkdirSync('generated', { recursive: true })
writeFileSync('generated/wasm_exec.js', readFileSync(join(root, 'lib/wasm/wasm_exec.js')))
execFileSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', 'generated/remote.wasm', './wasm'], {
  env: { ...process.env, GOOS: 'js', GOARCH: 'wasm', CGO_ENABLED: '0' },
  stdio: 'inherit',
})
