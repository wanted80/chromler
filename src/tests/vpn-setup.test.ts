import { httpVpnEnabled } from '../dashboard-data.ts'
import assert from 'node:assert/strict'
import { once } from 'node:events'
import { spawn } from 'node:child_process'
import { mkdtemp, mkdir, readdir, readFile, rm, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { test } from 'node:test'
import { parseRuntimeConfig } from '../runtime-config.ts'
import { installationConfig } from '../install-config.ts'
import {
  assertIndependentPools,
  prepareVpns,
  quotedSettings,
  wireguardIdentity,
  vpnSettings,
  BROWSER_CONTROL_AUTH,
  HTTP_CONTROL_AUTH,
} from '../vpn-setup.ts'

const source = (key: number) =>
  '[Interface]\nPrivateKey = ' +
  Buffer.alloc(32, key).toString('base64') +
  '\nAddress = 10.0.0.2/32\n[Peer]\nPublicKey = ' +
  Buffer.alloc(32, 3).toString('base64') +
  '\nPresharedKey = ' +
  Buffer.alloc(32, 4).toString('base64') +
  '\nEndpoint = bootstrap.example:1637\nAllowedIPs = 0.0.0.0/0\n'
const config = () =>
  parseRuntimeConfig(
    JSON.stringify({
      version: 1,
      vpns: {
        browser: { provider: 'airvpn', countries: ['Netherlands'] },
        http: { provider: 'airvpn', enabled: true, countries: ['Sweden'] },
      },
      chromler: {},
    }),
  )

await test('the setup lock protects the same retained volumes across checkout directories', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'deployment-owner-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  for (const dir of [
    'app/state',
    'browser-config',
    'http-config',
    'browser-control',
    'browser-status',
    'http-status',
    'run/secrets',
  ])
    await mkdir(join(root, dir), { recursive: true })
  await writeFile(join(root, 'run/secrets/browser.conf'), source(1))
  const settings = config()
  settings.vpns.http.enabled = false
  await writeFile(join(root, 'app/state/sites.json'), 'retained state')
  const original = { directory: '/original', adoptLegacy: false }
  await assert.rejects(prepareVpns(settings, 'validate', root, original), /no recorded owner/)
  await prepareVpns(settings, 'browser', root, { ...original, adoptLegacy: true })
  await prepareVpns(settings, 'validate', root, original)
  const before = await readFile(join(root, 'browser-config/staged.json'), 'utf8')
  settings.vpns.browser.countries = ['Sweden']
  await assert.rejects(
    prepareVpns(settings, 'browser', root, { directory: '/different', adoptLegacy: true }),
    /different deployment directory/,
  )
  assert.equal(await readFile(join(root, 'browser-config/staged.json'), 'utf8'), before)
  assert.equal(await readFile(join(root, 'app/state/sites.json'), 'utf8'), 'retained state')
})
await test('actual identities enforce independent pools, including WireGuard clamping', () => {
  const left = {
    version: 2 as const,
    provider: 'airvpn' as const,
    identity: wireguardIdentity(source(1)),
    countries: ['Netherlands'],
  }
  assertIndependentPools(left, { ...left, countries: ['Sweden'] })
  assert.throws(() => assertIndependentPools(left, { ...left, countries: ['netherlands'] }), /non-overlapping/)
  assert.throws(() => assertIndependentPools(left, { ...left, countries: ['NL'] }), /non-overlapping/)
  assertIndependentPools(left, { ...left, identity: wireguardIdentity(source(2)) })
  const key = Buffer.alloc(32, 1)
  key[0] ^= 7
  assert.equal(
    left.identity,
    wireguardIdentity(source(1).replace(Buffer.alloc(32, 1).toString('base64'), key.toString('base64'))),
  )
})
await test('swap preflight checks retained control credentials without creating or replacing them', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'swap-preflight-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const settings = config()
  const key = join(root, 'browser-control/key')
  await mkdir(join(root, 'run/secrets'), { recursive: true })
  for (const role of ['browser', 'http']) await writeFile(join(root, 'run/secrets', role + '.conf'), source(1))

  await prepareVpns(settings, 'validate-both', root)
  await assert.rejects(readFile(key), { code: 'ENOENT' })
  await prepareVpns(settings, 'offline-both', root)
  const original = await readFile(key, 'utf8')
  await prepareVpns(settings, 'validate-both', root)
  assert.ok((await readFile(key, 'utf8')) === original)
  for (const invalid of ['', 'invalid']) {
    await writeFile(key, invalid)
    for (const action of ['validate-both', 'offline-both'] as const)
      await assert.rejects(prepareVpns(settings, action, root), /Invalid browser control credential/)
    assert.ok((await readFile(key, 'utf8')) === invalid)
    for (const role of ['browser', 'http'])
      assert.equal(await readFile(join(root, role + '-config/ready'), 'utf8'), 'validated\n')
  }
})

await test('the installer accepts a shared WireGuard file only for independent pools', () => {
  const args = ['airvpn', 'Spain', 'true', 'airvpn', 'Sweden']
  const settings = parseRuntimeConfig(installationConfig(args, source(1)))
  assert.ok(settings.vpns.browser.enabled && settings.vpns.http.enabled)
  args[4] = 'Spain'
  assert.throws(() => installationConfig(args, source(1)), /non-overlapping/)
  assert.doesNotThrow(() => installationConfig(args, source(1), source(2)))
})

await test('HTTP-only install, validation and staging need no browser source or control credential', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'http-only-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const args = ['airvpn', 'Netherlands', 'true', 'airvpn', 'Sweden']
  const settings = parseRuntimeConfig(installationConfig(args, null, source(1)))
  assert.equal(settings.vpns.browser.enabled, false)
  assert.equal(settings.vpns.http.enabled, true)
  assert.throws(() => installationConfig(args, null), /Missing HTTP/)
  await mkdir(join(root, 'run/secrets'), { recursive: true })
  await writeFile(join(root, 'run/secrets/http.conf'), source(1))
  await prepareVpns(settings, 'validate', root)
  await prepareVpns(settings, 'http', root)
  await assert.rejects(readFile(join(root, 'browser-control/key')), { code: 'ENOENT' })
  await assert.rejects(readFile(join(root, 'browser-config/ready')), { code: 'ENOENT' })
  await assert.rejects(prepareVpns(settings, 'browser', root), /browser.enabled/)
  await assert.rejects(prepareVpns(settings, 'validate-both', root), /browser.enabled/)
  await mkdir(join(root, 'browser-control'))
  await writeFile(join(root, 'browser-control/key'), 'invalid')
  settings.vpns.browser.enabled = true
  await prepareVpns(settings, 'validate-http', root)
  await prepareVpns(settings, 'http', root)
  assert.equal(await readFile(join(root, 'http-config/ready'), 'utf8'), 'validated\n')
  assert.equal(await readFile(join(root, 'browser-control/key'), 'utf8'), 'invalid')
  await assert.rejects(prepareVpns(settings, 'validate', root), { code: 'ENOENT' })
})

await test('single-role setup preserves peer reservations and allows a switch after the peer stops', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'role-switch-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  for (const dir of ['run/secrets', 'browser-status', 'http-status']) await mkdir(join(root, dir), { recursive: true })
  const settings = config()
  await writeFile(join(root, 'run/secrets/browser.conf'), source(1))
  await prepareVpns(settings, 'validate-browser', root)
  await prepareVpns(settings, 'browser', root)
  const control = await readFile(join(root, 'browser-control/key'), 'utf8')
  const applied = await readFile(join(root, 'browser-config/staged.json'), 'utf8')
  await writeFile(join(root, 'browser-status/applied.json'), applied)
  await rm(join(root, 'run/secrets/browser.conf'))
  await writeFile(join(root, 'run/secrets/http.conf'), source(1))
  await prepareVpns(settings, 'http', root)
  const http = await readFile(join(root, 'http-config/staged.json'), 'utf8')
  assert.equal(await readFile(join(root, 'browser-config/staged.json'), 'utf8'), applied)
  settings.vpns.browser.enabled = false
  settings.vpns.http.countries = settings.vpns.browser.countries
  await assert.rejects(prepareVpns(settings, 'validate-http', root), /non-overlapping/)
  await assert.rejects(prepareVpns(settings, 'http', root), /non-overlapping/)
  await prepareVpns(settings, 'validate-disable-browser', root)
  assert.equal(await readFile(join(root, 'browser-status/applied.json'), 'utf8'), applied)
  await prepareVpns(settings, 'disable-browser', root)
  await assert.rejects(readFile(join(root, 'browser-config/ready')), { code: 'ENOENT' })
  assert.equal((await readdir(join(root, 'browser-config/revisions'))).length, 0)
  assert.ok((await readFile(join(root, 'browser-control/key'), 'utf8')) === control)
  assert.equal(await readFile(join(root, 'http-config/staged.json'), 'utf8'), http)
  assert.equal(await readFile(join(root, 'http-config/ready'), 'utf8'), 'validated\n')
  await prepareVpns(settings, 'http', root)
})

await test('renamed duplicate files, applied settings and unsafe one-sided country swaps', async () => {
  const root = await mkdtemp(join(tmpdir(), 'vpn-setup-'))
  try {
    for (const folder of ['run/secrets', 'browser-config', 'http-config', 'browser-status', 'http-status'])
      await mkdir(join(root, folder), { recursive: true })
    await writeFile(join(root, 'run/secrets/browser.conf'), source(1))
    await writeFile(join(root, 'run/secrets/http.conf'), source(1))
    const settings = config()
    await Promise.all([prepareVpns(settings, 'browser', root), prepareVpns(settings, 'http', root)])
    assert.equal(await readFile(join(root, 'browser-config/ready'), 'utf8'), 'validated\n')
    assert.equal(await readFile(join(root, 'http-config/ready'), 'utf8'), 'validated\n')
    const controlAuth = await readFile(join(root, 'browser-config/control-auth.toml'), 'utf8')
    const controlKey = await readFile(join(root, 'browser-control/key'), 'utf8')
    assert.ok(controlAuth.startsWith(BROWSER_CONTROL_AUTH))
    assert.ok(controlAuth.includes('routes = ["GET /v1/vpn/status", "PUT /v1/vpn/status"]\nauth = "apikey"'))
    assert.ok(/^[a-f0-9]{64}$/.test(controlKey))
    assert.ok(controlAuth.includes('apikey = "' + controlKey + '"'))
    assert.match(
      await readFile(join(root, 'browser-config/settings.env'), 'utf8'),
      /HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH='\/gluetun\/wireguard\/control-auth.toml'/,
    )
    assert.match(await readFile(join(root, 'http-config/settings.env'), 'utf8'), /CONTROL_SERVER_AUTH/)
    assert.equal(await readFile(join(root, 'http-config/control-auth.toml'), 'utf8'), HTTP_CONTROL_AUTH)
    assert.equal(await readFile(join(root, 'run/secrets/browser.conf'), 'utf8'), source(1))
    const staged = await readFile(join(root, 'http-config/staged.json'), 'utf8')
    await writeFile(join(root, 'http-status/applied.json'), staged)
    // New JSON is disjoint, but the running HTTP pool still occupies Sweden.
    settings.vpns.browser.countries = ['Sweden']
    settings.vpns.http.countries = ['Netherlands']
    await assert.rejects(prepareVpns(settings, 'browser', root), /non-overlapping/)
    await prepareVpns(settings, 'validate-both', root)
    assert.equal(await readFile(join(root, 'http-config/staged.json'), 'utf8'), staged)
    assert.equal(await readFile(join(root, 'http-status/applied.json'), 'utf8'), staged)
    await prepareVpns(settings, 'offline-both', root)
    settings.vpns.http.countries = ['Sweden']
    await assert.rejects(prepareVpns(settings, 'validate-both', root), /non-overlapping/)
    await assert.rejects(prepareVpns(settings, 'offline-both', root), /non-overlapping/)
    await writeFile(join(root, 'run/secrets/http.conf'), 'invalid')
    await assert.rejects(prepareVpns(settings, 'validate-both', root))
    await writeFile(join(root, 'run/secrets/http.conf'), source(2))
    await prepareVpns(settings, 'offline-both', root)
    assert.equal((await readFile(join(root, 'http-config/settings.env'), 'utf8')).includes("HTTPPROXY_LOG='off'"), true)
    assert.doesNotMatch(await readFile(join(root, 'browser-config/wg0.conf'), 'utf8'), /Endpoint|PublicKey/)
    await writeFile(join(root, 'http-status/applied.json'), '{bad')
    await assert.rejects(prepareVpns(settings, 'browser', root))
  } finally {
    await rm(root, { recursive: true, force: true })
  }
})

await test('browser control permissions allow only the local country read route', () => {
  assert.equal(
    BROWSER_CONTROL_AUTH,
    '[[roles]]\nname = "browser-country"\nroutes = ["GET /v1/publicip/ip"]\nauth = "none"\n',
  )
  const settings = vpnSettings(config().vpns.browser, 'browser')
  assert.equal(settings.HTTP_CONTROL_SERVER_ADDRESS, '127.0.0.1:8000')
  assert.equal(settings.FIREWALL_INPUT_PORTS, '3000,3002,9999')
  assert.equal(settings.HTTP_CONTROL_SERVER_AUTH_DEFAULT_ROLE, undefined)
})
await test('settings whitelist rejects arbitrary variables and quotes shell metacharacters', () => {
  assert.throws(() => quotedSettings({ EVIL: '1' }), /Unsafe/)
  assert.throws(() => quotedSettings({ SERVER_COUNTRIES: 'Netherlands\nEVIL=1' }), /Unsafe/)
  assert.equal(quotedSettings({ SERVER_COUNTRIES: "quote'$(id)" }), "SERVER_COUNTRIES='quote'\\''$(id)'\n")
})

await test('HTTP status grants only public IP metadata and keeps control mutations private', () => {
  assert.equal(HTTP_CONTROL_AUTH, '[[roles]]\nname = "http-status"\nroutes = ["GET /v1/publicip/ip"]\nauth = "none"\n')
  const settings = vpnSettings(config().vpns.http, 'http')
  assert.equal(settings.HTTP_CONTROL_SERVER_ADDRESS, '0.0.0.0:8000')
  assert.equal(settings.FIREWALL_INPUT_PORTS, '8000,8888,9999')
  assert.equal(settings.HTTP_CONTROL_SERVER_AUTH_DEFAULT_ROLE, undefined)
})

await test('setup acquires its volume lock after the previous owning process dies', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'vpn-lock-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  for (const dir of ['browser-config', 'run/secrets']) await mkdir(join(root, dir), { recursive: true })
  await writeFile(join(root, 'run/secrets/browser.conf'), source(1))
  const settings = config()
  settings.vpns.http.enabled = false
  settings.setup.lockTimeoutMs = 100
  settings.setup.lockPollIntervalMs = 10
  // The PID we kill owns the descriptor. No descendant inherits the lock.
  const owner = spawn('flock', [
    '-F',
    join(root, 'browser-config'),
    process.execPath,
    '-e',
    'process.stdout.write("ready"); setInterval(() => {}, 60000)',
  ])
  t.after(() => {
    owner.kill('SIGKILL')
  })
  await once(owner.stdout, 'data')
  await assert.rejects(prepareVpns(settings, 'validate', root), /Timed out waiting/)
  const exited = once(owner, 'exit')
  owner.kill('SIGKILL')
  await exited
  await prepareVpns(settings, 'browser', root)
  assert.equal(await readFile(join(root, 'browser-config/ready'), 'utf8'), 'validated\n')
})

await test('disabling a stopped HTTP role releases its reservation and obsolete credentials', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'disabled-pool-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  for (const dir of ['run/secrets', 'browser-config', 'http-config', 'browser-status', 'http-status'])
    await mkdir(join(root, dir), { recursive: true })
  for (const role of ['http', 'browser']) await writeFile(join(root, 'run/secrets', role + '.conf'), source(1))
  const settings = config()
  await prepareVpns(settings, 'offline-both', root)
  await writeFile(join(root, 'http-status/applied.json'), await readFile(join(root, 'http-config/staged.json')))
  assert.equal(await httpVpnEnabled(join(root, 'http-status'), false), true)
  settings.vpns.http.enabled = false
  settings.vpns.browser.countries = ['Sweden']
  await assert.rejects(prepareVpns(settings, 'browser', root), /non-overlapping/)
  await prepareVpns(settings, 'validate-disable-http', root)
  assert.equal(await httpVpnEnabled(join(root, 'http-status'), false), true)
  await prepareVpns(settings, 'disable-http', root)
  await prepareVpns(settings, 'browser', root)
  assert.equal(await httpVpnEnabled(join(root, 'http-status'), true), false)
  assert.equal((await readdir(join(root, 'http-config/revisions'))).length, 0)
  assert.equal((await readdir(join(root, 'browser-config/revisions'))).length, 1)
  assert.equal(await readFile(join(root, 'run/secrets/http.conf'), 'utf8'), source(1))
})
