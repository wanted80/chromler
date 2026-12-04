import { access, readFile } from 'node:fs/promises'
import { Agent, request } from 'node:http'
import { fileURLToPath } from 'node:url'
import { loadRuntimeConfig } from './runtime-config.ts'
import { parseAppliedVpn } from './applied-vpn.ts'
import { MAX_SNAPSHOT_BYTES } from './diagnostics.ts'

/** Fixed loopback endpoint, bounded body/deadline, no redirects and no inherited proxy. */
export function readTerminalStatus(
  port = 3000,
  path = '/status',
  maxBytes = 1024 * 1024,
  timeoutMs = 2000,
): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const agent = new Agent({ proxyEnv: {}, keepAlive: false })
    const call = request(
      { host: '127.0.0.1', port, path, agent, signal: AbortSignal.timeout(timeoutMs) },
      (response) => {
        const chunks: Buffer[] = []
        let size = 0
        response.on('error', reject)
        if (response.statusCode !== 200) {
          response.destroy()
          reject(new Error('Worker status unavailable'))
          return
        }
        response.on('data', (chunk: Buffer) => {
          size += chunk.length
          if (size > maxBytes) call.destroy(new Error('Worker status exceeds limit'))
          else chunks.push(chunk)
        })
        response.on('end', () => {
          try {
            resolve(JSON.parse(Buffer.concat(chunks).toString()) as unknown)
          } catch {
            reject(new Error('Worker status is invalid'))
          }
        })
      },
    )
    call.on('error', reject)
    call.once('close', () => agent.destroy())
    call.end()
  })
}

export async function httpVpnEnabled(directory: string, configured: boolean): Promise<boolean> {
  // A targeted HTTP apply leaves the worker's individual config bind mount on its old inode.
  for (const [file, enabled] of [
    ['disabled', false],
    ['applied.json', true],
  ] as const) {
    try {
      await access(directory + '/' + file)
      return enabled
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error
    }
  }
  return configured
}

async function main() {
  const args = process.argv.slice(2)
  if (args.some((arg) => arg !== '--observe')) throw new Error('Use --observe to request diagnostic observations')
  const config = await loadRuntimeConfig()
  const provider = async (path: string) => {
    try {
      return parseAppliedVpn(await readFile(path, 'utf8')).provider
    } catch {
      return 'pending'
    }
  }
  const [status, browserProvider, httpProvider, observations] = await Promise.all([
    readTerminalStatus().catch(() => ({ readinessError: 'Worker status endpoint unavailable' })),
    provider('/run/vpn-status/applied.json'),
    provider('/run/http-vpn-status/applied.json'),
    args.includes('--observe') && config.debug.enabled
      ? readTerminalStatus(3000, '/debug/snapshot', MAX_SNAPSHOT_BYTES, config.debug.httpTimeoutMs).catch(() => ({
          unavailable: true,
        }))
      : Promise.resolve(null),
  ])
  process.stdout.write(
    JSON.stringify({
      status,
      browserProvider,
      httpProvider,
      httpEnabled: await httpVpnEnabled('/run/http-vpn-status', config.vpns.http.enabled),
      debugEnabled: config.debug.enabled,
      pollIntervalMs: config.debug.pollIntervalMs,
      observations,
    }) + '\n',
  )
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  main().catch(() => {
    console.error('Cannot read status. Check the running worker and config.jsonc.')
    process.exitCode = 1
  })
}
