import { spawnSync } from 'node:child_process'
import { rmSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptsDirectory = dirname(fileURLToPath(import.meta.url))
const projectRoot = resolve(scriptsDirectory, '..')
const buildDirectory = resolve(projectRoot, 'build')
const tsBuildInfoFile = resolve(projectRoot, 'node_modules/.tmp/tsconfig.app.tsbuildinfo')

rmSync(buildDirectory, { force: true, recursive: true })
rmSync(tsBuildInfoFile, { force: true })

function runCommand(command, args) {
  const result = spawnSync(command, args, {
    cwd: projectRoot,
    stdio: 'inherit',
  })

  if (result.status !== 0 || result.signal) {
    process.exit(result.status ?? 1)
  }
}

runCommand('tsc', ['--build'])
runCommand(process.execPath, ['scripts/copy-browser-profile-assets.mjs'])
