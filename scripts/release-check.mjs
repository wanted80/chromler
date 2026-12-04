import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'

const read = (path) => readFileSync(new URL('../' + path, import.meta.url), 'utf8')
const pkg = JSON.parse(read('package.json'))
assert.equal(pkg.name, 'chromler')
assert.equal(pkg.private, true, 'npm publication must remain disabled')
assert.equal(pkg.license, 'MIT')
for (const field of ['bin', 'exports', 'main'])
  assert.ok(!Object.hasOwn(pkg, field), 'The private build manifest must omit ' + field)
assert.equal(read('src/chromler.ts').match(/const VERSION = '([^']+)'/)?.[1], pkg.version)
assert.equal(JSON.parse(read('.release-please-manifest.json'))['.'], pkg.version)
assert.equal(read('Dockerfile').match(/org.opencontainers.image.version="([^"]+)"/)?.[1], pkg.version)
assert.equal(read('cli/Cargo.toml').match(/^version = "([^"]+)"/m)?.[1], pkg.version)
assert.equal(read('cli/Cargo.lock').match(/^name = "chromler-cli"\nversion = "([^"]+)"/m)?.[1], pkg.version)
for (const path of ['compose.yaml', '.env.example'])
  assert.ok(read(path).includes('ghcr.io/wanted80/chromler:' + pkg.version), path + ' must match the release')
if (process.argv[2]) assert.equal(process.argv[2], 'v' + pkg.version, 'release tag must match the Chromler version')
console.log('Chromler release identity and version sources match ' + pkg.version + '.')
