import { readDeploymentClaim, reserveDeploymentState, type DeploymentClaim } from './deployment-owner.ts'
import { createHash, createPrivateKey, createPublicKey, randomUUID, randomBytes } from 'node:crypto'
import { spawnSync } from 'node:child_process'
import { open, mkdir, readdir, readFile, rename, rm, writeFile, symlink, chown, chmod } from 'node:fs/promises'
import { setTimeout as delay } from 'node:timers/promises'
import { fileURLToPath } from 'node:url'
import { ConfigurationError, loadRuntimeConfig, type RuntimeConfig, type VpnConfig } from './runtime-config.ts'
import { prepareWireguardConfig } from './wireguard.ts'
import { httpVpnCountry } from './http-vpn-status.ts'
import { parseAppliedVpn, type AppliedVpn } from './applied-vpn.ts'
import { providerFilters } from './vpn-providers.ts'

type Role = 'browser' | 'http'

/** Hash the derived public key, including WireGuard's X25519 clamping, not the filename or secret text. */
export function wireguardIdentity(input: string): string {
  let inInterface = false
  const keys: string[] = []
  for (const raw of input.split(/\r?\n/)) {
    const line = raw.replace(/[#;].*$/, '').trim()
    if (line.startsWith('[')) inInterface = line === '[Interface]'
    else if (inInterface && /^PrivateKey\s*=/.test(line)) keys.push(line.slice(line.indexOf('=') + 1).trim())
  }
  if (keys.length !== 1 || !/^[A-Za-z0-9+/]{43}=$/.test(keys[0])) throw new Error('Invalid WireGuard identity')
  const privateKey = createPrivateKey({
    key: Buffer.concat([Buffer.from('302e020100300506032b656e04220420', 'hex'), Buffer.from(keys[0], 'base64')]),
    format: 'der',
    type: 'pkcs8',
  })
  return createHash('sha256')
    .update(createPublicKey(privateKey).export({ format: 'der', type: 'spki' }))
    .digest('hex')
}

export function assertIndependentPools(left: AppliedVpn, right: AppliedVpn): void {
  if (left.provider !== right.provider || left.identity !== right.identity) return
  const normalize = (country: string) => (httpVpnCountry(country)?.name ?? country).trim().toLowerCase()
  if (
    !left.countries.length ||
    !right.countries.length ||
    left.countries.some((country) => right.countries.some((other) => normalize(other) === normalize(country)))
  )
    throw new Error(
      'Shared WireGuard identity requires explicit non-overlapping countries; stop both VPNs before swapping pools',
    )
}

export function vpnSettings(vpn: VpnConfig, role: Role): Record<string, string> {
  return {
    VPN_SERVICE_PROVIDER: vpn.provider,
    VPN_TYPE: 'wireguard',
    FIREWALL: 'on',
    ...providerFilters(vpn),
    HEALTH_RESTART_VPN: 'on',
    HEALTH_SERVER_ADDRESS: '0.0.0.0:9999',
    UPDATER_PERIOD: vpn.serverUpdates.intervalHours + 'h',
    UPDATER_MIN_RATIO: String(vpn.serverUpdates.minRatio / 100),
    UPDATER_VPN_SERVICE_PROVIDERS: vpn.provider,
    PUBLICIP_FILE: '/run/vpn-status/ip',
    FIREWALL_INPUT_PORTS: role === 'browser' ? '3000,3002,9999' : '8000,8888,9999',
    HTTPPROXY: role === 'http' ? 'on' : 'off',
    HTTPPROXY_LOG: 'off',
    HTTPPROXY_LISTENING_ADDRESS: ':8888',
    HTTPPROXY_STEALTH: 'on',
    HTTP_CONTROL_SERVER_ADDRESS: role === 'browser' ? '127.0.0.1:8000' : '0.0.0.0:8000',
    HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH: '/gluetun/wireguard/control-auth.toml',
  }
}

export function quotedSettings(settings: Record<string, string>): string {
  const whitelist = new Set(
    Object.keys(
      vpnSettings(
        {
          provider: 'airvpn',
          countries: [],
          regions: [],
          cities: [],
          names: [],
          hostnames: [],
          recovery: { automatic: true },
          serverUpdates: { intervalHours: 24, minRatio: 80 },
        },
        'browser',
      ),
    ),
  )
  return (
    Object.entries(settings)
      .map(([key, value]) => {
        if (!whitelist.has(key) || /[\r\n\0]/.test(value)) throw new Error('Unsafe Gluetun setting')
        return key + "='" + value.replaceAll("'", "'\\''") + "'"
      })
      .join('\n') + '\n'
  )
}

// Generated into a root-owned, read-only configuration mount. Never enable shell tracing.
export const START_WRAPPER =
  '#!/bin/sh\nset -eu\ntest -f /gluetun/wireguard/ready\nset -a\n. /gluetun/wireguard/settings.env\nset +a\ncp /gluetun/wireguard/staged.json /run/vpn-status/applied.json.tmp\nchmod 644 /run/vpn-status/applied.json.tmp\nmv /run/vpn-status/applied.json.tmp /run/vpn-status/applied.json\nrm -f /run/vpn-status/ip /run/vpn-status/disabled /run/vpn-status/http-healthy-since\nrm -f /run/http-vpn-health/healthy-since\nexec /gluetun-entrypoint\n'

export const HTTP_HEALTH_WRAPPER = `#!/bin/sh
set -eu
stamp=/run/http-vpn-health/healthy-since
if /gluetun-entrypoint healthcheck; then
  if [ ! -s "$stamp" ] || [ /run/vpn-status/applied.json -nt "$stamp" ] || [ /run/vpn-status/ip -nt "$stamp" ]; then
    temporary="$stamp.$$"
    trap 'rm -f "$temporary"' EXIT
    date +%s > "$temporary"
    mv "$temporary" "$stamp"
  fi
else
  rm -f "$stamp"
  exit 1
fi
`

export const BROWSER_CONTROL_AUTH =
  '[[roles]]\nname = "browser-country"\nroutes = ["GET /v1/publicip/ip"]\nauth = "none"\n'

export const HTTP_CONTROL_AUTH = '[[roles]]\nname = "http-status"\nroutes = ["GET /v1/publicip/ip"]\nauth = "none"\n'

async function readApplied(path: string): Promise<AppliedVpn | undefined> {
  let data: string
  try {
    data = await readFile(path, 'utf8')
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ENOENT') return undefined
    throw new Error('Cannot read the other VPN pool; refusing an unsafe change', { cause: error })
  }
  return parseAppliedVpn(data)
}

async function pruneRevisions(directory: string, active?: string): Promise<void> {
  const revisions = directory + '/revisions'
  let names: string[]
  try {
    names = await readdir(revisions)
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ENOENT') return
    throw error
  }
  for (const name of names) {
    if (/^[\da-f]{8}-(?:[\da-f]{4}-){3}[\da-f]{12}$/.test(name) && 'revisions/' + name !== active)
      await rm(revisions + '/' + name, { recursive: true, force: true })
  }
}

type SetupAction = Role | 'offline-both' | 'validate' | 'validate-disable-http' | 'disable-http'

export async function prepareVpns(
  config: RuntimeConfig,
  role: SetupAction,
  root = '',
  claim?: DeploymentClaim,
): Promise<void> {
  const roles: Role[] = config.vpns.http.enabled ? ['browser', 'http'] : ['browser']
  if (role === 'http' && !config.vpns.http.enabled) throw new Error('vpns.http.enabled must be true')
  const inputs = {
    browser: await readFile(root + '/run/secrets/browser.conf', 'utf8'),
    http: config.vpns.http.enabled ? await readFile(root + '/run/secrets/http.conf', 'utf8') : '',
  }
  const staged = Object.fromEntries(
    roles.map((name) => [
      name,
      {
        version: 2 as const,
        provider: config.vpns[name].provider,
        identity: wireguardIdentity(inputs[name]),
        countries: config.vpns[name].countries,
      },
    ]),
  ) as Record<Role, AppliedVpn>
  if (roles.includes('http')) assertIndependentPools(staged.browser, staged.http)
  // Validate both input files before any write. Provider mode does not resolve the source endpoint.
  const output = new Map(
    roles.map((name) => [name, prepareWireguardConfig(inputs[name], config.vpns[name].provider)] as const),
  )
  if ((role === 'validate-disable-http' || role === 'disable-http') && config.vpns.http.enabled)
    throw new Error('Disable the HTTP VPN before releasing its pool')
  const directoryPath = root + '/browser-config'
  await mkdir(directoryPath, { recursive: true })
  // flock on the inherited descriptor shares the parent's open file description.
  // Kernel teardown releases it even when the setup container is killed.
  const lock = await open(directoryPath, 'r')
  try {
    const deadline = Date.now() + config.setup.lockTimeoutMs
    for (;;) {
      const result = spawnSync('flock', ['-n', '-E', '75', '3'], {
        stdio: ['ignore', 'ignore', 'ignore', lock.fd],
      })
      if (result.error) throw result.error
      if (result.status === 0) break
      if (result.status !== 75) throw new Error('Cannot lock the VPN setup volume')
      const remaining = deadline - Date.now()
      if (remaining <= 0) throw new Error('Timed out waiting for another VPN setup')
      await delay(Math.min(config.setup.lockPollIntervalMs, remaining))
    }
    if (claim) await reserveDeploymentState(root, claim)
    if (role === 'validate-disable-http') return
    if (role === 'disable-http') {
      // The host coordinator has stopped http-vpn. Remove readiness before releasing its reservation.
      await rm(root + '/http-health/healthy-since', { force: true })
      await rm(root + '/http-config/ready', { force: true })
      await writeFile(root + '/http-status/disabled', 'disabled\n', { mode: 0o644 })
      await rm(root + '/http-status/applied.json', { force: true })
      await rm(root + '/http-config/staged.json', { force: true })
      await rm(root + '/http-config/current', { force: true })
      await pruneRevisions(root + '/http-config')
      return
    }
    const affected = role === 'validate' || role === 'offline-both' ? roles : [role]
    for (const name of affected) {
      if (role !== 'offline-both') {
        const other = name === 'browser' ? 'http' : 'browser'
        for (const path of ['/' + other + '-status/applied.json', '/' + other + '-config/staged.json']) {
          const existing = await readApplied(root + path)
          if (existing) assertIndependentPools(staged[name], existing)
        }
      }
    }
    if (role === 'validate') return
    if (affected.includes('http')) {
      const healthDirectory = root + '/http-health'
      await mkdir(healthDirectory, { recursive: true, mode: 0o700 })
      if (process.getuid?.() === 0) await chown(healthDirectory, 1000, 1000)
      await chmod(healthDirectory, 0o700)
    }
    const controlDirectory = root + '/browser-control'
    await mkdir(controlDirectory, { recursive: true, mode: 0o700 })
    await chmod(controlDirectory, 0o700)
    let controlKey: string
    try {
      controlKey = (await readFile(controlDirectory + '/key', 'utf8')).trim()
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error
      controlKey = randomBytes(32).toString('hex')
      await writeFile(controlDirectory + '/key', controlKey, { mode: 0o600, flag: 'wx' })
    }
    if (!/^[a-f0-9]{64}$/.test(controlKey)) throw new Error('Invalid browser control credential')
    if (process.getuid?.() === 0) {
      await chown(controlDirectory, 1000, 1000)
      await chown(controlDirectory + '/key', 1000, 1000)
    }
    await chmod(controlDirectory + '/key', 0o600)
    // An interrupted setup must never start a partly applied pair of pools.
    for (const name of affected) await rm(root + '/' + name + '-config/ready', { force: true })
    for (const name of affected) {
      const directory = root + '/' + name + '-config'
      await mkdir(directory, { recursive: true, mode: 0o700 })
      const revision = 'revisions/' + randomUUID()
      await mkdir(directory + '/' + revision, { recursive: true, mode: 0o700 })
      const files = {
        'wg0.conf': output.get(name)!,
        'settings.env': quotedSettings(vpnSettings(config.vpns[name], name)),
        'staged.json': JSON.stringify(staged[name]),
        ...(name === 'http' ? { 'health.sh': HTTP_HEALTH_WRAPPER } : {}),
        'control-auth.toml':
          name === 'browser'
            ? BROWSER_CONTROL_AUTH +
              '\n[[roles]]\nname = "browser-recovery"\nroutes = ["GET /v1/vpn/status", "PUT /v1/vpn/status"]\nauth = "apikey"\napikey = "' +
              controlKey +
              '"\n'
            : HTTP_CONTROL_AUTH,
      }
      for (const [filename, text] of Object.entries(files)) {
        await writeFile(directory + '/' + revision + '/' + filename, text, { mode: 0o600 })
      }
      // Aliases remain stable; one rename commits credentials, settings and pool metadata together.
      for (const filename of Object.keys(files)) {
        await rm(directory + '/' + filename + '.next', { force: true })
        await symlink('current/' + filename, directory + '/' + filename + '.next')
        await rename(directory + '/' + filename + '.next', directory + '/' + filename)
      }
      await writeFile(directory + '/start.sh.tmp', START_WRAPPER, { mode: 0o600 })
      await rename(directory + '/start.sh.tmp', directory + '/start.sh')
      await rm(directory + '/current.next', { force: true })
      await symlink(revision, directory + '/current.next')
      await rename(directory + '/current.next', directory + '/current')
      await pruneRevisions(directory, revision)
    }
    for (const name of affected) await writeFile(root + '/' + name + '-config/ready', 'validated\n', { mode: 0o600 })
  } finally {
    await lock.close()
  }
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {
    const role = process.argv[2]
    if (!['browser', 'http', 'offline-both', 'validate', 'validate-disable-http', 'disable-http'].includes(role))
      throw new Error(
        'Use browser, http, validate, validate-disable-http, disable-http (after stopping HTTP), or offline-both (after stopping both VPNs)',
      )
    const claim = await readDeploymentClaim(
      process.env.CHROMLER_DEPLOYMENT_DIR ?? '',
      process.env.CHROMLER_ADOPT_LEGACY === '1',
    )
    await prepareVpns(await loadRuntimeConfig(), role as SetupAction, '', claim)
    console.log('VPN settings validated/prepared; original files preserved and credentials not logged.')
  } catch (error) {
    console.error(
      error instanceof ConfigurationError
        ? error.message
        : error instanceof Error && !/private|key|configur.*line|JSON|position/i.test(error.message)
          ? error.message
          : 'VPN setup failed; inspect secret mounts and configuration without logging credentials',
    )
    process.exitCode = 1
  }
}
