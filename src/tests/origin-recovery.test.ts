import assert from 'node:assert/strict'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { type HTTPResponse } from 'puppeteer'
import { createWorker, type WorkerOptions } from '../worker.ts'
import { CrawlHttpError, DEFAULT_BROWSER_FINGERPRINT_PROFILE, type CrawlResult } from '../chromler.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { recoveryDefaults } from '../operational-settings.ts'

const origin = 'https://site.example'
const denial = (url: string, retryAfter?: string) =>
  new CrawlHttpError({
    status: () => 406,
    statusText: () => 'Fixture denial',
    url: () => url,
    headers: () => (retryAfter ? { 'retry-after': retryAfter } : {}),
  } as unknown as HTTPResponse)
const content = (url: string): CrawlResult => ({
  content: '<main>Fixture</main>',
  targetUrl: url,
  finalUrl: url,
  status: 200,
  browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  browserRuntimeInfo: { name: 'fixture', version: '1', versionString: 'fixture/1', executablePath: null },
})
const rotation = {
  ...recoveryDefaults,
  enabled: true,
  maxOriginRecoveryCycles: 2,
  tunnelSettleMs: 1,
  controlTimeoutMs: 1,
  cycleTimeoutMs: 1000,
  reconnectTimeoutMs: 100,
  pollIntervalMs: 5,
  cooldownMs: 1,
  backoffMs: 5,
  reselectionDelayMs: 1,
  originFailureCooldownMs: 60000,
}
async function fixture(t: TestContext, options: Partial<WorkerOptions> = {}) {
  const worker = await createWorker({
    minIntervalMs: 0,
    schedulerIntervalMs: 5,
    crawlDeadlineMs: 3000,
    maxNavigationAttempts: 1,
    vpnRotation: rotation,
    stopTunnel: async () => {},
    tunnelStopped: async () => true,
    tunnelHealthy: async () => true,
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    createSession: async () => ({ connected: () => true, close: async () => {}, crawl: async (url) => content(url) }),
    ...options,
  })
  t.after(() => worker.close())
  await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
  const address = worker.server.address()
  assert.ok(address && typeof address !== 'string')
  const endpoint = `http://127.0.0.1:${address.port}`
  return {
    worker,
    request: (url: string, statuses?: number[], allowedOrigins = [new URL(url).origin]) =>
      fetch(endpoint + '/crawl', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
        body: JSON.stringify({ url, allowedOrigins, extraBlockStatuses: statuses }),
      }),
    status: async () =>
      (await fetch(endpoint + '/status')).json() as Promise<{
        ready: boolean
        recovery: { running: boolean; origins: Record<string, { cycles: number; retryAt: number }> }
      }>,
  }
}
async function settled(f: Awaited<ReturnType<typeof fixture>>) {
  for (let i = 0; i < 100; i++) {
    const status = await f.status()
    if (!status.recovery.running && status.ready) return status
    await delay(5)
  }
  return assert.fail('Recovery did not settle')
}

await test('different URLs share a persisted cap; terminal jobs skip navigation and other origins continue', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'origin-limit-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  let address = 1
  let crawls = 0
  let changes = 0
  const options: Partial<WorkerOptions> = {
    statePath: join(root, 'policy.json'),
    checkVpn: async () => ({ ip: '192.0.2.' + address, country: getBrowserProfileCountry('Netherlands')! }),
    reconnect: async () => {
      address++
      changes++
    },
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url, overrides) => {
        crawls++
        if (new URL(url).pathname === '/redirect-stopped') await overrides?.navigationGuard?.(origin + '/blocked')
        if (new URL(url).origin === origin) throw denial(url)
        return content(url)
      },
    }),
  }
  const f = await fixture(t, options)
  for (const path of ['/first', '/second']) {
    const response = await f.request(origin + path, [406])
    assert.equal(response.status, 502)
    assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'SITE_BLOCKED')
    await settled(f)
  }
  const last = await f.request(origin + '/third', [406])
  assert.equal(last.status, 503)
  assert.equal(((await last.json()) as { error: { code: string } }).error.code, 'SITE_VPN_RECOVERY_EXHAUSTED')
  assert.ok(Number(last.headers.get('retry-after')) > 0)
  assert.equal(changes, 2)
  const before = crawls
  for (const statuses of [undefined, [], [406]]) {
    const stopped = await f.request(origin + '/more', statuses)
    assert.equal(stopped.status, 503)
    assert.equal(((await stopped.json()) as { error: { code: string } }).error.code, 'SITE_VPN_RECOVERY_EXHAUSTED')
  }
  assert.equal(crawls, before)
  assert.equal((await f.request('https://other.example/page')).status, 200)
  const redirected = await f.request('https://other.example/redirect-stopped', [], ['https://other.example', origin])
  assert.equal(redirected.status, 503)
  assert.equal(((await redirected.json()) as { error: { code: string } }).error.code, 'SITE_VPN_RECOVERY_EXHAUSTED')
  await f.worker.close()
  const restarted = await fixture(t, {
    ...options,
    vpnRotation: { ...rotation, enabled: false, originFailureCooldownMs: 1 },
  })
  assert.equal((await restarted.request(origin + '/restart')).status, 503)
  assert.equal(changes, 2, 'neither restart nor disabling rotation removes the timed stop')
  assert.equal(crawls, before + 2)
})

await test('successful main-document content resets the shared budget', async (t) => {
  let address = 1
  let requests = 0
  const f = await fixture(t, {
    maxNavigationAttempts: 3,
    vpnRotation: { ...rotation, maxOriginRecoveryCycles: 1 },
    checkVpn: async () => ({ ip: '192.0.2.' + address, country: getBrowserProfileCountry('Netherlands')! }),
    reconnect: async () => {
      address++
    },
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        if (++requests % 2) throw denial(url)
        return content(url)
      },
    }),
  })
  for (const path of ['/first', '/second']) assert.equal((await f.request(origin + path, [406])).status, 200)
  assert.equal(address, 3)
  assert.equal((await f.status()).recovery.origins[origin], undefined)
})

await test('exhaustion rejects parked jobs and preserves a longer Retry-After on allowed redirects', async (t) => {
  let changes = 0
  let release!: () => void
  let entered!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const started = new Promise<void>((resolve) => {
    entered = resolve
  })
  t.after(() => release())
  const redirect = 'https://redirect.example'
  const f = await fixture(t, {
    vpnRotation: { ...rotation, maxOriginRecoveryCycles: 1, originFailureCooldownMs: 1000, maxReselections: 1 },
    reconnect: async () => {
      changes++
      entered()
      await gate
    },
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async () => {
        throw denial(redirect + '/denied', '120')
      },
    }),
  })
  const first = f.request(origin + '/redirect', [406], [origin, redirect])
  const firstResponse = await first
  assert.equal(firstResponse.status, 502)
  await started
  const parked = f.request(redirect + '/queued', [406])
  release()
  const stopped = await parked
  assert.equal(stopped.status, 503)
  const error = ((await stopped.json()) as { error: { code: string; retryAfterMs: number } }).error
  assert.equal(error.code, 'SITE_VPN_RECOVERY_EXHAUSTED')
  assert.ok(error.retryAfterMs > 110000)
  assert.ok(Number(stopped.headers.get('retry-after')) >= 110)
  assert.equal(changes, 1)
  assert.equal((await f.request(redirect + '/later')).status, 503)
})
