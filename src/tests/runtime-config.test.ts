import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { test } from 'node:test'
import { parseTree } from 'jsonc-parser'
import { configurationSchema, type Schema } from '../config-schema.ts'
import { vpnSettings } from '../vpn-setup.ts'
import { parseRuntimeConfig, ConfigurationError } from '../runtime-config.ts'

const minimal = {
  version: 1,
  vpns: {
    browser: { provider: 'airvpn', countries: ['Netherlands'] },
    http: { provider: 'airvpn', countries: ['Sweden'] },
  },
  chromler: {},
}

await test('configured browser binaries must be outside the directories owned by the updater', () => {
  const parse = (executablePath: string) =>
    parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { browser: { executablePath } } }))
  for (const path of ['installations/1.2.3.4/chrome', 'other/../staging/chrome', '/staging/./chrome'])
    assert.throws(() => parse('/app/browsers/' + path), /chromler.browser.executablePath/)
  assert.doesNotThrow(() => parse('/app/browsers/staging-custom/chrome'))
})

await test('browser updates and scheduling default on and accept explicit opt-outs', () => {
  const parseUpdates = (browserUpdates = {}) =>
    parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { browserUpdates } })).chromler.browserUpdates

  const defaults = parseUpdates()
  assert.equal(defaults.enabled, true)
  assert.equal(defaults.automatic, true)
  assert.deepEqual(parseUpdates({ automatic: false }), { ...defaults, automatic: false })
  assert.deepEqual(parseUpdates({ enabled: false }), { ...defaults, enabled: false, automatic: false })
  assert.deepEqual(parseUpdates({ enabled: false, automatic: false }), parseUpdates({ enabled: false }))
  assert.deepEqual(parseUpdates({ enabled: false, automatic: true }), parseUpdates({ enabled: false }))
})
await test('VPN settlement and reconnection fit the cycle and the reduced crawl deadline', () => {
  const defaults = parseRuntimeConfig(JSON.stringify(minimal)).chromler
  assert.equal(defaults.crawlDeadlineMs, 420000)
  assert.equal(defaults.vpnRotation.tunnelSettleMs, 240000)
  assert.equal(defaults.vpnRotation.cycleTimeoutMs, 330000)
  for (const vpnRotation of [
    { tunnelSettleMs: 0 },
    { tunnelSettleMs: -1 },
    { tunnelSettleMs: 1.5 },
    { cycleTimeoutMs: 309999 },
    { tunnelSettleMs: 330000 },
  ])
    assert.throws(
      () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { vpnRotation } })),
      ConfigurationError,
    )
  assert.equal(
    parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { vpnRotation: { tunnelSettleMs: 250000 } } })).chromler
      .vpnRotation.tunnelSettleMs,
    250000,
  )
})
await test('origin recovery limits have documented defaults and reject invalid counts or durations', () => {
  const defaults = parseRuntimeConfig(JSON.stringify(minimal)).chromler.vpnRotation
  assert.equal(defaults.maxOriginRecoveryCycles, 3)
  assert.equal(defaults.originFailureCooldownMs, 86400000)
  const overrides = { maxOriginRecoveryCycles: 5, originFailureCooldownMs: 3600000 }
  const configured = parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { vpnRotation: overrides } }))
  assert.equal(configured.chromler.vpnRotation.maxOriginRecoveryCycles, 5)
  assert.equal(configured.chromler.vpnRotation.originFailureCooldownMs, 3600000)
  for (const invalid of [
    { maxOriginRecoveryCycles: 0 },
    { maxOriginRecoveryCycles: 1.5 },
    { maxOriginRecoveryCycles: 1001 },
    { originFailureCooldownMs: 0 },
    { originFailureCooldownMs: -1 },
    { originFailureCooldownMs: Infinity },
  ])
    assert.throws(
      () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { vpnRotation: invalid } })),
      ConfigurationError,
    )
})
await test('JSONC accepts comments/trailing commas; all defaults match the reference', async () => {
  const source = await readFile('config.example.jsonc', 'utf8')
  const config = parseRuntimeConfig(source)
  const defaults = parseRuntimeConfig(JSON.stringify(minimal))
  assert.deepEqual(config, defaults)
  assert.equal(config.debug.enabled, false)
  assert.equal(config.vpns.browser.enabled, true)
  assert.equal(config.vpns.http.enabled, false)
  assert.deepEqual(JSON.parse(await readFile('config.schema.json', 'utf8')), configurationSchema)
})
await test('every schema property has explanatory comments in the example, including optional alternatives', async () => {
  const source = (await readFile('config.example.jsonc', 'utf8')).replace(/^(\s*)\/\/ (?=[{}"])/gm, '$1')
  const parsed = parseRuntimeConfig(source)
  assert.equal(parsed.chromler.browser.os, 'windows')
  const root = parseTree(source)!
  const check = (schema: Schema, node: NonNullable<ReturnType<typeof parseTree>>) => {
    if (schema.type === 'object') {
      for (const [key, child] of Object.entries(schema.properties!)) {
        const property = node.children!.find((item) => item.children![0].value === key)
        assert.ok(property, 'Missing example property: ' + key)
        const prefix = source.slice(0, property.offset).trimEnd().split('\n')
        assert.match(prefix.at(-1)!, /\/\/ /, 'Missing adjacent comment: ' + key)
        assert.ok(child.description.length > 90, 'Insufficient explanation: ' + key)
        check(child, property.children![1])
      }
    } else if (schema.type === 'array' && schema.items?.type === 'object') check(schema.items, node.children![0])
  }
  check(configurationSchema, root)
})
await test('useful locations reject syntax, duplicate/unknown keys and invalid runtime settings', () => {
  for (const source of [
    '{"version":1,"version":1}',
    '{"version":1,"typo":3}',
    '{bad}',
    JSON.stringify({ ...minimal, chromler: { ...minimal.chromler, maxQueue: 0 } }),
    JSON.stringify({ ...minimal, debug: { pollIntervalMs: 999 } }),
    JSON.stringify({
      ...minimal,
      vpns: { ...minimal.vpns, browser: { provider: 'airvpn', countries: ['Sweden', 'sweden'] } },
    }),
    JSON.stringify({ ...minimal, chromler: { ...minimal.chromler, browser: { unknownSetting: true } } }),
    JSON.stringify({
      ...minimal,
      chromler: { ...minimal.chromler, exitVerification: { expectedIps: ['192.0.2.1'], forbiddenIps: ['192.0.2.1'] } },
    }),
    JSON.stringify({
      ...minimal,
      vpns: { ...minimal.vpns, browser: { provider: 'airvpn', countries: ['Sweden'], unknownSetting: true } },
    }),
  ])
    assert.throws(
      () => parseRuntimeConfig(source, 'fixture.jsonc'),
      (error) => error instanceof ConfigurationError && /fixture.jsonc:\d+:\d+:/.test(error.message),
    )
})

await test('site-specific origins and statuses belong to individual requests', () => {
  for (const allowedOrigins of [[], ['https://catalog.example']]) {
    assert.throws(
      () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { allowedOrigins } })),
      /chromler.allowedOrigins is unknown/,
    )
  }
  assert.throws(
    () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { extraBlockStatuses: [406] } })),
    /chromler.extraBlockStatuses is unknown/,
  )
})

await test('documentation covers generated VPN settings', async () => {
  const docs = await readFile('docs/configuration.md', 'utf8')
  const config = parseRuntimeConfig(await readFile('config.example.jsonc', 'utf8'))
  for (const key of Object.keys(vpnSettings(config.vpns.browser, 'browser'))) assert.ok(docs.includes(key), key)
})

await test('worker OS accepts supported families and defaults to Windows', () => {
  assert.equal(parseRuntimeConfig(JSON.stringify(minimal)).chromler.browser.os, 'windows')
  for (const os of ['windows', 'macos', 'native'])
    assert.equal(
      parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { browser: { os } } })).chromler.browser.os,
      os,
    )
  for (const os of ['random', 'linux', 'Windows', '', null])
    assert.throws(
      () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { browser: { os } } })),
      /chromler.browser.os/,
    )
})

await test('all browser countries require mappings while HTTP country selections remain independent', () => {
  const vpns = {
    browser: { provider: 'airvpn', countries: ['Netherlands', 'Czechia', 'UK', 'se'] },
    http: { provider: 'airvpn', enabled: true, countries: ['United States', 'Canada'] },
  }
  const config = parseRuntimeConfig(JSON.stringify({ ...minimal, vpns }))
  assert.deepEqual(config.vpns.browser.countries, ['Netherlands', 'Czech Republic', 'United Kingdom', 'Sweden'])
  assert.deepEqual(config.vpns.http.countries, vpns.http.countries)
  assert.equal(vpnSettings(config.vpns.http, 'http').SERVER_COUNTRIES, 'United States,Canada')
  for (const countries of [
    ['Netherlands', 'United States'],
    ['UK', 'United Kingdom'],
    ['Netherlands', 'NL'],
  ])
    assert.throws(
      () =>
        parseRuntimeConfig(
          JSON.stringify({ ...minimal, vpns: { ...vpns, browser: { provider: 'airvpn', countries } } }),
        ),
      /vpns.browser.countries/,
    )
})

await test('metadata timing defaults preserve provider limits and bounded verification', () => {
  const defaults = parseRuntimeConfig(JSON.stringify(minimal)).chromler.vpnMetadata
  assert.equal(defaults.recoveryDelayMs, 60000)
  assert.equal(defaults.revalidateMs, 30000)
  for (const vpnMetadata of [
    { requestTimeoutMs: 15001 },
    { ifconfigIntervalMs: 59999 },
    { maxAgeMs: 60001 },
    { revalidateMs: 60001 },
    { healthIntervalMs: 60001 },
    { retryInitialMs: 300001 },
    { healthIntervalMs: 0 },
    { unknown: 1 },
  ])
    assert.throws(
      () => parseRuntimeConfig(JSON.stringify({ ...minimal, chromler: { vpnMetadata } })),
      ConfigurationError,
    )
})
