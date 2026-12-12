import assert from 'node:assert/strict'
import { test } from 'node:test'
import { mkdtemp, mkdir, readFile, rm, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { parseRuntimeConfig } from '../runtime-config.ts'
import { VPN_PROVIDERS } from '../vpn-providers.ts'
import { vpnSettings, prepareVpns, assertIndependentPools } from '../vpn-setup.ts'
import { parseAppliedVpn } from '../applied-vpn.ts'

const minimal = {
  version: 1,
  vpns: {
    browser: { provider: 'airvpn', countries: ['Netherlands'] },
    http: { provider: 'airvpn', countries: ['Sweden'] },
  },
  chromler: {},
}
for (const provider of VPN_PROVIDERS) {
  await test(provider + ' selects its native WireGuard provider, updater and required country constraints', () => {
    const config = parseRuntimeConfig(
      JSON.stringify({
        ...minimal,
        vpns: {
          ...minimal.vpns,
          browser: { provider, countries: ['Netherlands'] },
        },
      }),
    )
    const settings = vpnSettings(config.vpns.browser, 'browser')
    assert.equal(settings.VPN_SERVICE_PROVIDER, provider)
    assert.equal(settings.UPDATER_VPN_SERVICE_PROVIDERS, provider)
    assert.equal(settings.VPN_TYPE, 'wireguard')
    assert.equal(settings.SERVER_COUNTRIES, provider === 'windscribe' ? '' : 'Netherlands')
    assert.equal(settings.SERVER_REGIONS, provider === 'windscribe' ? 'Netherlands' : '')
    assert.equal(settings.FIREWALL, 'on')
    assert.equal(settings.HEALTH_RESTART_VPN, 'on')
  })
}
await test('both tunnels require a supported explicit provider even when HTTP is disabled', () => {
  for (const role of ['browser', 'http'] as const)
    for (const provider of [undefined, '', 'custom', 'openvpn', 'AirVPN', null]) {
      const source = structuredClone(minimal) as unknown as { vpns: Record<string, Record<string, unknown>> }
      source.vpns[role].provider = provider
      assert.throws(() => parseRuntimeConfig(JSON.stringify(source)), new RegExp('vpns.' + role + '.provider'))
    }
})
await test('unsupported provider filters fail and Proton VPN server names accept catalog hash characters', () => {
  for (const [provider, field] of [
    ['mullvad', 'regions'],
    ['fastestvpn', 'regions'],
    ['protonvpn', 'regions'],
    ['ivpn', 'names'],
    ['nordvpn', 'names'],
    ['surfshark', 'names'],
    ['windscribe', 'names'],
  ]) {
    assert.throws(
      () =>
        parseRuntimeConfig(
          JSON.stringify({
            ...minimal,
            vpns: { ...minimal.vpns, browser: { provider, countries: ['Netherlands'], [field]: ['Example'] } },
          }),
        ),
      /unsupported/,
    )
  }
  const config = parseRuntimeConfig(
    JSON.stringify({
      ...minimal,
      vpns: { ...minimal.vpns, browser: { provider: 'protonvpn', countries: ['Netherlands'], names: ['NL#42'] } },
    }),
  )
  assert.equal(vpnSettings(config.vpns.browser, 'browser').SERVER_NAMES, 'NL#42')
})
await test('Windscribe country groups translate to catalog regions and cannot select a foreign region', () => {
  const config = parseRuntimeConfig(
    JSON.stringify({
      ...minimal,
      vpns: {
        ...minimal.vpns,
        http: {
          provider: 'windscribe',
          countries: ['Canada', 'United States', 'United Kingdom', 'Japan', 'Bosnia and Herzegovina'],
        },
      },
    }),
  )
  assert.equal(
    vpnSettings(config.vpns.http, 'http').SERVER_REGIONS,
    'Canada East,Canada West,WINDFLIX CA,US Central,US East,US West,WINDFLIX US,United Kingdom,WINDFLIX UK,Japan,WINDFLIX JP,Bosnia',
  )
  config.vpns.http.regions = ['Canada East']
  assert.equal(vpnSettings(config.vpns.http, 'http').SERVER_REGIONS, 'Canada East')
  config.vpns.http.regions = ['Germany']
  assert.throws(() => vpnSettings(config.vpns.http, 'http'), /selected countries/)
})
await test('applied state requires the current version and explicit provider; independent providers can overlap', () => {
  const state = { version: 2, provider: 'airvpn', identity: 'a'.repeat(64), countries: ['Canada'] }
  const applied = parseAppliedVpn(JSON.stringify(state))
  assert.deepEqual(applied, state)
  assert.throws(() => assertIndependentPools(applied, { ...applied, countries: ['CA'] }), /non-overlapping/)
  assertIndependentPools(applied, { ...applied, provider: 'mullvad' })
  for (const invalid of [
    null,
    {},
    { ...state, version: 1 },
    { ...state, version: 3 },
    { ...state, provider: undefined },
    { ...state, provider: 'custom' },
    { ...state, identity: 'invalid' },
  ])
    assert.throws(() => parseAppliedVpn(JSON.stringify(invalid)))
})
await test('offline setup supports disabled HTTP, mixed providers and atomic credential validation', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'chromler-providers-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  await mkdir(join(root, 'run/secrets'), { recursive: true })
  const source =
    '[Interface]\nPrivateKey = ' +
    Buffer.alloc(32, 1).toString('base64') +
    '\nAddress = 10.0.0.2/32\n[Peer]\nPresharedKey = ' +
    Buffer.alloc(32, 3).toString('base64') +
    '\n'
  await writeFile(join(root, 'run/secrets/browser.conf'), source)
  const config = parseRuntimeConfig(JSON.stringify(minimal))
  await prepareVpns(config, 'browser', root)
  const previous = await readFile(join(root, 'browser-config/staged.json'), 'utf8')
  assert.equal(parseAppliedVpn(previous).provider, 'airvpn')
  await assert.rejects(readFile(join(root, 'run/secrets/http.conf')), { code: 'ENOENT' })
  config.vpns.http.enabled = true
  config.vpns.http.provider = 'mullvad'
  config.vpns.http.countries = ['Netherlands']
  await writeFile(join(root, 'run/secrets/http.conf'), source)
  await prepareVpns(config, 'offline-both', root)
  assert.equal(parseAppliedVpn(await readFile(join(root, 'http-config/staged.json'), 'utf8')).provider, 'mullvad')
  assert.match(await readFile(join(root, 'http-config/settings.env'), 'utf8'), /VPN_SERVICE_PROVIDER='mullvad'/)
  await writeFile(join(root, 'run/secrets/http.conf'), '[Interface]\nPrivateKey = invalid\n')
  await assert.rejects(prepareVpns(config, 'validate', root))
  await assert.rejects(prepareVpns(config, 'offline-both', root))
  await prepareVpns(config, 'browser', root)
  assert.equal(await readFile(join(root, 'browser-config/staged.json'), 'utf8'), previous)
  assert.equal(await readFile(join(root, 'run/secrets/browser.conf'), 'utf8'), source)
})
