import assert from 'node:assert/strict'
import { copyFile, mkdtemp, readFile, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { type HTTPResponse } from 'puppeteer'
import { createWorker, type WorkerOptions } from '../worker.ts'
import { CrawlHttpError, DEFAULT_BROWSER_FINGERPRINT_PROFILE, type CrawlResult } from '../chromler.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { recoveryDefaults } from '../operational-settings.ts'
import { SitePolicy } from '../worker-policy.ts'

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
  const statePath = join(root, 'policy.json')
  const options: Partial<WorkerOptions> = {
    statePath,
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
  await restarted.worker.close()
  const restored = join(root, 'restored.json')
  for (const suffix of ['', '.mirror']) await copyFile(statePath + suffix, restored + suffix)
  const partial = await fixture(t, { ...options, statePath: restored, vpnRotation: { ...rotation, enabled: false } })
  const refused = await partial.request(origin + '/partial')
  assert.partialDeepStrictEqual(await refused.json(), { error: { code: 'SITE_VPN_RECOVERY_EXHAUSTED' } })
  assert.ok(Number(refused.headers.get('retry-after')) > 50)
  assert.equal(crawls, before + 2)
  assert.equal((await partial.request('https://other.example/available')).status, 200)
  const now = Date.now
  t.mock.method(Date, 'now', () => now() + rotation.originFailureCooldownMs + 1)
  assert.equal((await partial.request(origin + '/expired')).status, 502)
  assert.equal(crawls, before + 4)
})

await test('embedded requests honor persisted rejections for the attempt exit until expiry', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'resource-exit-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const allowed: (boolean | void)[] = []
  let address = 1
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
        if (new URL(url).origin === origin) throw denial(url)
        allowed.push(await overrides?.requestGuard?.(origin + '/resource'))
        return content(url)
      },
    }),
  }
  const f = await fixture(t, options)
  assert.equal((await f.request(origin + '/denied', [406])).status, 502)
  await settled(f)
  const other = 'https://other.example/page'
  assert.equal((await f.request(other)).status, 200)
  await f.worker.close()
  address = 1
  const restarted = await fixture(t, options)
  assert.equal((await restarted.request(other)).status, 200)
  const now = Date.now
  t.mock.method(Date, 'now', () => now() + rotation.rejectedExitRetentionMs + 1)
  assert.equal((await restarted.request(other)).status, 200)
  assert.deepEqual(allowed, [true, false, true])
  assert.equal(changes, 1)
})

for (const verification of ['changed', 'failed']) {
  await test(`rejection belongs to the attempt exit when verification ${verification} during cleanup`, async (t) => {
    const root = await mkdtemp(join(tmpdir(), 'attempt-exit-'))
    t.after(() => rm(root, { recursive: true, force: true }))
    const statePath = join(root, 'sites.json')
    let address = '192.0.2.1'
    let closing!: () => void
    const teardown = new Promise<void>((resolve) => {
      closing = resolve
    })
    let release!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    const f = await fixture(t, {
      statePath,
      checkVpn: async () => {
        if (!address) throw new Error('Verification unavailable')
        return { ip: address, country: getBrowserProfileCountry('Netherlands')! }
      },
      reconnect: async () => {
        address = '192.0.2.3'
      },
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          try {
            throw denial(url)
          } finally {
            closing()
            await gate
          }
        },
      }),
    })
    const pending = f.request(origin + '/denied', [406])
    try {
      await teardown
      address = verification === 'changed' ? '192.0.2.2' : ''
      if (address) assert.equal((await f.worker.verify()).ip, address)
      else await assert.rejects(f.worker.verify(), /Verification unavailable/)
    } finally {
      release()
    }
    assert.equal((await pending).status, 502)
    await settled(f)
    await f.worker.close()
    const saved = JSON.parse(await readFile(statePath + '.recovery', 'utf8')) as {
      rejected: Record<string, Record<string, number>>
    }
    assert.deepEqual(Object.keys(saved.rejected[origin]), ['192.0.2.1'])
    const restarted = await fixture(t, { statePath })
    assert.partialDeepStrictEqual(await (await restarted.request(origin)).json(), {
      error: { code: 'VPN_EXIT_REJECTED' },
    })
  })
}

await test('a longer redirect delay preserves a restored origin stop across another restart', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'restored-stop-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const statePath = join(root, 'sites.json')
  const policy = new SitePolicy(statePath, 0)
  await policy.mirrorOriginStops({ [origin]: { retryAt: Date.now() + 60000 } })
  const source = 'https://redirect.example'
  const f = await fixture(t, {
    statePath,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url, overrides) => {
        await overrides?.onRetryAfter?.(url, origin + '/landing', 120000, true)
        return content(url)
      },
    }),
  })
  assert.equal((await f.request(source, [], [source, origin])).status, 429)
  const assertStopped = async (worker: typeof f) => {
    const response = await worker.request(origin)
    assert.equal(response.status, 503)
    assert.partialDeepStrictEqual(await response.json(), { error: { code: 'SITE_VPN_RECOVERY_EXHAUSTED' } })
    assert.ok(Number(response.headers.get('retry-after')) > 110)
  }
  await assertStopped(f)
  await f.worker.close()
  const restarted = await fixture(t, { statePath })
  await assertStopped(restarted)
  assert.equal((await restarted.request('https://unrelated.example')).status, 200)
  const now = Date.now
  t.mock.method(Date, 'now', () => now() + 120001)
  assert.equal((await restarted.request(origin)).status, 200)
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
  const root = await mkdtemp(join(tmpdir(), 'origin-backoff-'))
  const statePath = join(root, 'sites.json')
  t.after(() => rm(root, { recursive: true, force: true }))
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
    statePath,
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
  await f.worker.close()
  const restored = join(root, 'restored.json')
  await copyFile(statePath + '.mirror', restored + '.mirror')
  const partial = await fixture(t, { statePath: restored })
  const response = await partial.request(redirect + '/restored')
  assert.partialDeepStrictEqual(await response.json(), { error: { code: 'SITE_VPN_RECOVERY_EXHAUSTED' } })
  assert.ok(Number(response.headers.get('retry-after')) >= 110)
})
