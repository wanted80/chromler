import { readdir, readFile, stat } from 'node:fs/promises'
import { isAbsolute, resolve } from 'node:path'
import { writeAtomic } from './atomic-state.ts'

export type DeploymentClaim = { directory: string; adoptLegacy: boolean }

export async function readDeploymentClaim(directory: string, adoptLegacy: boolean): Promise<DeploymentClaim> {
  const [actual, claimed] = await Promise.all(
    ['compose.yaml', 'claimed-compose.yaml'].map((file) => stat('/run/chromler-deployment/' + file, { bigint: true })),
  )
  if (!isAbsolute(directory) || /[\0\r\n]/.test(directory) || actual.ino !== claimed.ino || actual.dev !== claimed.dev)
    throw new Error('Run Compose from the deployment directory or set CHROMLER_DEPLOYMENT_DIR to its physical path')
  return { directory: resolve(directory), adoptLegacy }
}

/** Call under the shared setup lock before mutating retained volumes. */
export async function reserveDeploymentState(root: string, claim: DeploymentClaim, dryRun = false): Promise<void> {
  const path = root + '/app/state/.deployment-owner.json'
  try {
    const owner: unknown = JSON.parse(await readFile(path, 'utf8'))
    if (owner !== claim.directory)
      throw new Error(
        'Retained volumes belong to a different deployment directory; use a distinct Compose project name',
      )
    return
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error
  }
  if (!claim.adoptLegacy) {
    for (const directory of [
      '/app/state',
      '/browser-config',
      '/http-config',
      '/browser-control',
      '/browser-status',
      '/http-status',
    ]) {
      if ((await readdir(root + directory)).length)
        throw new Error(
          'Retained volumes have no recorded owner; verify the original deployment and run chromler validate',
        )
    }
  }
  if (!dryRun) await writeAtomic(path, claim.directory)
}
