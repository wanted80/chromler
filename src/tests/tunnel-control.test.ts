import assert from 'node:assert/strict'
import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { createTunnelControl, createTunnelStatus } from '../vpn-recovery.ts'
import { VpnMetadataCoordinator } from '../vpn-metadata.ts'
import { WorkerError } from '../worker-policy.ts'
import { createWorker } from '../worker.ts'
import { recoveryDefaults, vpnMetadataDefaults } from '../operational-settings.ts'
import { DEFAULT_BROWSER_FINGERPRINT_PROFILE } from '../chromler.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'

await test('tunnel control authenticates reads and mutations, validates responses and bounds requests', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'control-test-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const keyPath = join(root, 'key')
  const key = 'a'.repeat(64)
  await writeFile(keyPath, key)
  const calls: string[] = []
  const request: typeof fetch = async (url, options) => {
    assert.equal(url, 'http://127.0.0.1:8000/v1/vpn/status')
    assert.equal(new Headers(options?.headers).get('X-API-Key'), key)
    assert.equal(options?.redirect, 'error')
    if (options?.method === 'PUT') {
      assert.equal(typeof options.body, 'string')
      calls.push(options.body as string)
    } else calls.push(options?.method ?? '')
    return Response.json({ status: 'stopped' })
  }
  assert.equal(await createTunnelStatus(100, keyPath, request)(), 'stopped')
  await createTunnelControl(100, keyPath, request)(new AbortController().signal)
  await createTunnelControl(100, keyPath, request, 'stopped')(new AbortController().signal)
  assert.deepEqual(calls, ['GET', '{"status":"running"}', '{"status":"stopped"}'])
  await assert.rejects(
    createTunnelControl(
      100,
      keyPath,
      async () => new Response('', { status: 401 }),
      'stopped',
    )(new AbortController().signal),
    /control failed/,
  )
  for (const response of [
    new Response('', { status: 401 }),
    new Response('', { status: 429, headers: { 'Retry-After': '60' } }),
    new Response('', { status: 503 }),
    new Response('bad'),
    Response.json({ status: 'unknown' }),
    Response.json(null),
  ]) {
    let reads = 0
    await assert.rejects(
      createTunnelStatus(2000, keyPath, async () => {
        reads++
        return response
      })(),
    )
    assert.equal(reads, 1)
  }
  await assert.rejects(
    createTunnelStatus(20, keyPath, async (_url, options) => {
      await delay(1000, undefined, { signal: options?.signal ?? undefined })
      return Response.json({ status: 'running' })
    })(),
  )
  await writeFile(keyPath, 'invalid')
  await assert.rejects(createTunnelControl(100, keyPath, request)(new AbortController().signal), /credential/)
  assert.equal(calls.length, 3)
})

await test('only status reads retry a lost connection and share one cancellable control timeout', async (t) => {
  const summaries: string[] = []
  t.mock.method(console, 'log', (message: string) => {
    summaries.push(message)
  })
  const root = await mkdtemp(join(tmpdir(), 'control-test-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const keyPath = join(root, 'key')
  await writeFile(keyPath, 'a'.repeat(64))
  const cause = Object.assign(new Error('connection reset'), { code: 'ECONNRESET' })
  const lost = new TypeError('fetch failed', { cause })
  const signals: AbortSignal[] = []
  const read = createTunnelStatus(2000, keyPath, async (_, options) => {
    assert.ok(options?.signal)
    signals.push(options.signal)
    if (signals.length === 1) throw lost
    return Response.json({ status: 'stopped' })
  })
  assert.equal(await read(), 'stopped')
  assert.equal(signals.length, 2)
  assert.equal(signals[0], signals[1])
  assert.match(summaries[0], /"outcome":"success","tunnelStatus":"stopped","firstSocketCode":"ECONNRESET","retries":1/)

  const controller = new AbortController()
  let reads = 0
  const cancelled = createTunnelStatus(2000, keyPath, async () => {
    reads++
    setImmediate(() => controller.abort())
    throw lost
  })
  await assert.rejects(cancelled(controller.signal), { name: 'AbortError' })
  assert.equal(reads, 1)
  assert.match(summaries[1], /"outcome":"cancelled","tunnelStatus":null,"firstSocketCode":"ECONNRESET","retries":0/)

  let first = true
  const timeout = createTunnelStatus(500, keyPath, async (_, options) => {
    if (first) {
      first = false
      throw lost
    }
    await delay(2000, undefined, { signal: options?.signal ?? undefined })
    return Response.json({ status: 'running' })
  })
  await assert.rejects(timeout(), { name: 'TimeoutError' })
  assert.match(summaries[2], /"outcome":"timeout","tunnelStatus":null,"firstSocketCode":"ECONNRESET","retries":1/)

  for (const status of ['running', 'stopped'] as const) {
    let writes = 0
    const change = createTunnelControl(
      2000,
      keyPath,
      async () => {
        writes++
        throw lost
      },
      status,
    )
    await assert.rejects(change(new AbortController().signal), lost)
    assert.equal(writes, 1)
  }
  assert.equal(summaries.length, 3)
})

await test('the worker recovers a stopped tunnel before navigating the accepted job', async (t) => {
  let status: 'running' | 'stopped' = 'running'
  let ip = '192.0.2.1'
  let changes = 0
  let crawls = 0
  const metadata = new VpnMetadataCoordinator({
    timing: { ...vpnMetadataDefaults, ipifyIntervalMs: 1 },
    observe: async () => ({
      healthy: status === 'running',
      version: ip,
      providerIp: ip,
      countries: ['Netherlands'],
      metadata: { public_ip: ip, country: 'Netherlands' },
    }),
    request: async () => new Response(ip),
  })
  t.after(() => metadata.close())
  const worker = await createWorker({
    checkVpn: async (fresh, signal) => {
      const exit = await metadata.check('browser', fresh, signal)
      return { ip: exit.exitIp, country: getBrowserProfileCountry(exit.countryCode)! }
    },
    vpnRotation: {
      ...recoveryDefaults,
      enabled: true,
      tunnelSettleMs: 1,
      controlTimeoutMs: 1,
      cycleTimeoutMs: 1000,
      reconnectTimeoutMs: 100,
      pollIntervalMs: 5,
    },
    stopTunnel: async () => {},
    tunnelStopped: async () => true,
    tunnelHealthy: async () => true,
    reconnect: async () => {
      changes++
      status = 'running'
      ip = '192.0.2.2'
    },
    minIntervalMs: 0,
    schedulerIntervalMs: 5,
    crawlDeadlineMs: 2000,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        assert.equal(status, 'running')
        assert.equal(changes, 1)
        crawls++
        return {
          content: '<main>Recovered</main>',
          finalUrl: url,
          targetUrl: url,
          status: 200,
          browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
          browserRuntimeInfo: { name: 'fixture', version: '1', versionString: 'fixture/1', executablePath: null },
        }
      },
    }),
  })
  t.after(() => worker.close())
  for (let i = 0; i < 100 && !worker.browserStatus().ready; i++) await delay(5)
  assert.equal(worker.browserStatus().ready, true)
  status = 'stopped'
  const result = await worker.submit(
    {
      url: 'https://fixture.example/page',
      allowedOrigins: new Set(['https://fixture.example']),
      extraBlockStatuses: new Set(),
      timeoutMs: 1000,
    },
    new AbortController().signal,
  )
  assert.equal(result.status, 200)
  assert.equal(crawls, 1)
  assert.equal(changes, 1)
  assert.deepEqual(worker.browserStatus().recovery.origins, {})
})

await test('a crawl deadline during settlement does not cancel or shorten shared recovery', async (t) => {
  let stopped = false
  let stops = 0
  let starts = 0
  let shutdownAt = 0
  const worker = await createWorker({
    checkVpn: async () => {
      if (stopped) throw new WorkerError('VPN_UNAVAILABLE', 'Fixture stopped tunnel', 503, null, true)
      return { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
    },
    vpnRotation: {
      ...recoveryDefaults,
      enabled: true,
      tunnelSettleMs: 120,
      cycleTimeoutMs: 1000,
      reconnectTimeoutMs: 100,
      controlTimeoutMs: 1,
      pollIntervalMs: 5,
    },
    stopTunnel: async () => {
      stops++
      stopped = true
      shutdownAt = Date.now()
    },
    tunnelStopped: async () => stopped,
    reconnect: async () => {
      assert.ok(Date.now() - shutdownAt >= 120)
      starts++
      stopped = false
    },
    tunnelHealthy: async () => !stopped,
    crawlDeadlineMs: 90,
    schedulerIntervalMs: 5,
    minIntervalMs: 0,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => ({
        content: '<main>Fixture</main>',
        targetUrl: url,
        finalUrl: url,
        status: 200,
        browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
        browserRuntimeInfo: { name: 'fixture', version: '1', versionString: 'fixture/1', executablePath: null },
      }),
    }),
  })
  t.after(() => worker.close())
  for (let i = 0; i < 100 && !worker.browserStatus().ready; i++) await delay(5)
  assert.equal(worker.browserStatus().ready, true)
  stopped = true
  const job = {
    url: 'https://fixture.example/page',
    allowedOrigins: new Set(['https://fixture.example']),
    extraBlockStatuses: new Set<number>(),
    timeoutMs: 1000,
  }
  await assert.rejects(
    worker.submit(job, new AbortController().signal),
    (error) => error instanceof WorkerError && error.code === 'CRAWL_DEADLINE_EXCEEDED',
  )
  assert.equal(starts, 0)
  assert.equal(worker.browserStatus().recovery.tunnelPhase, 'settling')
  const result = await worker.submit(job, new AbortController().signal)
  assert.equal(result.status, 200)
  assert.equal(stops, 1)
  assert.equal(starts, 1)
})
