import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import assert from 'node:assert/strict'
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises'
import { createServer, request as httpRequest } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { createWorker, type WorkerOptions } from '../worker.ts'
import {
  type CrawlResult,
  DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  CrawlContentError,
  CrawlHttpError,
} from '../chromler.ts'
import { type HTTPResponse, TimeoutError } from 'puppeteer'
import { WorkerError } from '../worker-policy.ts'
import { VpnMetadataCoordinator } from '../vpn-metadata.ts'
import { recoveryDefaults, vpnMetadataDefaults } from '../operational-settings.ts'
import { createTunnelStatus } from '../vpn-recovery.ts'

const job = (url: string, overrides: Record<string, unknown> = {}) => ({
  url,
  allowedOrigins: [new URL(url).origin],
  ...overrides,
})

const resultFor = (url: string): CrawlResult => ({
  content: '<main>Fixture</main>',
  targetUrl: url,
  finalUrl: url,
  status: 200,
  browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  browserRuntimeInfo: { executablePath: null, name: 'fixture', version: '1', versionString: 'fixture/1' },
})

const httpFailure = (status: number, url: string, retryAfter?: string) =>
  new CrawlHttpError({
    status: () => status,
    statusText: () => 'Fixture error',
    url: () => url,
    headers: () => (retryAfter === undefined ? {} : { 'retry-after': retryAfter }),
  } as unknown as HTTPResponse)

await test('a retry retains the failed phase in diagnostics until the next attempt completes', async () => {
  let release!: () => void
  let entered!: () => void
  const retryStarted = new Promise<void>((resolve) => {
    entered = resolve
  })
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  let attempts = 0
  const f = await fixture({
    diagnostics: { enabled: true, pollIntervalMs: 1000 },
    browser: { retryDelayMs: 1 },
    schedulerIntervalMs: 5,
    createSession: async (_profile, diagnostics) => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        diagnostics?.setPhase('initial-content')
        if (++attempts === 1) throw new TimeoutError('HTML read exceeded its limit; private details')
        entered()
        await gate
        return resultFor(url)
      },
    }),
  })
  try {
    await (await f.request('/debug/snapshot')).text()
    const pending = f.request('/crawl', job('https://example.test/private?token=secret'))
    await retryStarted
    const snapshot = await (await f.request('/debug/snapshot')).text()
    const data = JSON.parse(snapshot) as {
      latest: { timingsMs: Record<string, number>; outcome: { code: string } }
    }
    assert.equal(data.latest.outcome.code, 'CRAWL_FAILED')
    assert.ok(data.latest.timingsMs['initial-content'] >= 0)
    assert.doesNotMatch(snapshot, /private|token|secret/)
    release()
    assert.equal((await pending).status, 200)
    assert.equal(attempts, 2)
    const after = (await (await f.request('/debug/snapshot')).json()) as {
      latest: { outcome: { code: string } }
    }
    assert.equal(after.latest.outcome.code, 'OK')
  } finally {
    release()
    await f.worker.close()
  }
})

await test('a parked cooling origin does not prevent an eligible origin from completing', async () => {
  const crawled: string[] = []
  const f = await fixture({
    schedulerIntervalMs: 5,
    queueTimeoutMs: 30,
    crawlDeadlineMs: 200,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawled.push(url)
        if (url.startsWith('https://cooling.test')) throw httpFailure(429, url, '3600')
        return resultFor(url)
      },
    }),
  })
  try {
    assert.equal((await f.request('/crawl', job('https://cooling.test/first'))).status, 502)
    const parked = f.request('/crawl', job('https://cooling.test/second'))
    const eligible = await f.request('/crawl', job('https://eligible.test/page'))
    assert.equal(eligible.status, 200)
    const expired = await parked
    assert.equal(expired.status, 504)
    const error = ((await expired.json()) as { error: { code: string; retryAfterMs: number } }).error
    assert.equal(error.code, 'CRAWL_DEADLINE_EXCEEDED')
    assert.ok(error.retryAfterMs > 3500000)
    assert.deepEqual(crawled, ['https://cooling.test/first', 'https://eligible.test/page'])
  } finally {
    await f.worker.close()
  }
})

async function fixture(options: Partial<WorkerOptions> = {}) {
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    minIntervalMs: 0,
    crawlDeadlineMs: 1000,
    createSession: async () => ({ connected: () => true, close: async () => {}, crawl: async (url) => resultFor(url) }),
    ...options,
  })
  await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
  const address = worker.server.address()
  assert.ok(address && typeof address !== 'string')
  const origin = `http://127.0.0.1:${address.port}`
  const request = (path: string, body?: unknown, headers: Record<string, string> = {}) =>
    fetch(origin + path, {
      method: body === undefined ? 'GET' : 'POST',
      headers: { 'Content-Type': 'application/json', ...headers },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  return { worker, origin, request }
}

await test('generic crawl failures return the original message and nested network error without private URLs', async () => {
  const f = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async () => {
        const cause = Object.assign(new Error('getaddrinfo EAI_AGAIN example.test'), { code: 'EAI_AGAIN' })
        throw new TypeError('fetch failed at https://user:password@example.test/private?token=secret', { cause })
      },
    }),
  })
  try {
    const response = await f.request('/crawl', job('https://example.test/'))
    assert.equal(response.status, 502)
    assert.partialDeepStrictEqual(await response.json(), {
      error: {
        code: 'CRAWL_FAILED',
        message: 'fetch failed at [redacted URL]',
        retryAfterMs: null,
        originalError: {
          name: 'TypeError',
          message: 'fetch failed at [redacted URL]',
          cause: { name: 'Error', message: 'getaddrinfo EAI_AGAIN example.test', code: 'EAI_AGAIN' },
        },
      },
    })
  } finally {
    await f.worker.close()
  }
})

await test('every crawl requires an explicit valid origin list before any target is touched', async () => {
  let crawls = 0
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls++
        return resultFor(url)
      },
    }),
  })
  try {
    for (const allowedOrigins of [
      undefined,
      null,
      '',
      'https://example.test',
      {},
      [],
      [null],
      [12],
      ['https://example.test', 'https://example.test'],
      ['*'],
      ['https://*.example.test'],
      ['https://example.test/'],
      ['https://example.test/path'],
      ['https://example.test?query=1'],
      ['https://example.test#fragment'],
      ['https://user:password@example.test'],
      ['http://example.test'],
      ['https://example.test:8443'],
      ['https://127.0.0.1'],
      ['https://10.0.0.1'],
      ['https://[::1]'],
      ['https://localhost'],
      ['https://app.localhost'],
      ['https://' + 'a'.repeat(250) + '.test'],
      Array.from({ length: 101 }, (_, i) => `https://site-${i}.test`),
    ]) {
      const response = await request('/crawl', { url: 'https://example.test/', allowedOrigins })
      assert.equal(response.status, 400)
      assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'INVALID_REQUEST')
    }
    for (const url of ['https://outside.test/', 'https://user:password@example.test/', 'not a URL']) {
      const response = await request('/crawl', { url, allowedOrigins: ['https://example.test'] })
      assert.equal(response.status, 400)
      assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'TARGET_NOT_ALLOWED')
    }
    assert.equal(crawls, 0)
  } finally {
    await worker.close()
  }
})

await test('optional extra block statuses are validated before any crawl starts', async () => {
  let crawls = 0
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls++
        return resultFor(url)
      },
    }),
  })
  try {
    for (const extraBlockStatuses of [
      null,
      406,
      '406',
      {},
      [null],
      [true],
      ['406'],
      [399],
      [600],
      [403],
      [429],
      [406, 403],
      [406.5],
      [406, 406],
      Array.from({ length: 101 }, (_, i) => i + 450),
    ]) {
      const response = await request('/crawl', job('https://example.test/', { extraBlockStatuses }))
      assert.equal(response.status, 400)
      assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'INVALID_REQUEST')
    }
    assert.equal((await request('/crawl', job('https://example.test/', { unknownSetting: true }))).status, 400)
    assert.equal(crawls, 0)
    for (const extraBlockStatuses of [
      undefined,
      [],
      [406],
      [400, 599],
      Array.from({ length: 100 }, (_, i) => i + 450),
    ]) {
      assert.equal((await request('/crawl', job('https://example.test/', { extraBlockStatuses }))).status, 200)
    }
    assert.equal(crawls, 5)
  } finally {
    await worker.close()
  }
})

await test('additional statuses classify each job without creating a manual pause', async () => {
  let crawls = 0
  const { worker, request } = await fixture({
    diagnostics: { enabled: true, pollIntervalMs: 1000 },
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls++
        throw httpFailure(406, url)
      },
    }),
  })
  try {
    await (await request('/debug/snapshot')).text()
    for (const extraBlockStatuses of [undefined, [], [451], [406], undefined, [], [451]]) {
      const response = await request('/crawl', job('https://example.test/', { extraBlockStatuses }))
      const code = extraBlockStatuses?.includes(406) ? 'SITE_BLOCKED' : 'UPSTREAM_HTTP_ERROR'
      assert.equal(response.status, 502)
      const body = (await response.json()) as {
        error: { code: string; message: string; upstreamStatus: number; upstreamStatusText: string }
      }
      assert.equal(body.error.code, code)
      assert.equal(body.error.upstreamStatus, 406)
      assert.equal(body.error.upstreamStatusText, 'Fixture error')
      assert.equal(body.error.message, 'Failed to load page: 406 Fixture error')
      const snapshot = (await (await request('/debug/snapshot')).json()) as {
        latest: { outcome: { code: string; phase: string; elapsedMs: number; upstreamStatus: number } }
      }
      assert.partialDeepStrictEqual(snapshot.latest.outcome, { code, phase: 'browser-crawl', upstreamStatus: 406 })
      assert.ok(snapshot.latest.outcome.elapsedMs >= 0)
    }
    assert.equal(crawls, 7)
  } finally {
    await worker.close()
  }
})

await test('queued jobs cannot replace or inherit extra statuses in HTTP error responses', async () => {
  for (const firstBlocks of [false, true]) {
    let release!: () => void
    let started!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    const running = new Promise<void>((resolve) => {
      started = resolve
    })
    let crawls = 0
    const { worker, request } = await fixture({
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          if (++crawls === 1) {
            started()
            await gate
          }
          throw httpFailure(406, url)
        },
      }),
    })
    try {
      const first = request('/crawl', job('https://first.test/', { extraBlockStatuses: firstBlocks ? [406] : [] }))
      await running
      const second = request('/crawl', job('https://second.test/', { extraBlockStatuses: firstBlocks ? [] : [406] }))
      let queued = 0
      for (let i = 0; i < 50 && !queued; i++) {
        queued = ((await (await request('/status')).json()) as { queued: number }).queued
        if (!queued) await delay(10)
      }
      assert.equal(queued, 1)
      release()
      for (const [response, blocked] of [
        [await first, firstBlocks],
        [await second, !firstBlocks],
      ] as const) {
        assert.equal(response.status, 502)
        assert.equal(
          ((await response.json()) as { error: { code: string } }).error.code,
          blocked ? 'SITE_BLOCKED' : 'UPSTREAM_HTTP_ERROR',
        )
      }
      const status = (await (await request('/status')).json()) as {
        browserStarts: number
      }
      assert.equal(status.browserStarts, 1)
      assert.equal(crawls, 2)
    } finally {
      release()
      await worker.close()
    }
  }
})

await test('Retry-After still creates a cooldown when a status is not an additional denial', async () => {
  let crawls = 0
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls++
        throw httpFailure(406, url, '120')
      },
    }),
  })
  try {
    const response = await request('/crawl', job('https://example.test/', { extraBlockStatuses: [451] }))
    assert.equal(response.status, 502)
    assert.equal(response.headers.get('retry-after'), '120')
    const error = ((await response.json()) as { error: { code: string; retryAfterMs: number } }).error
    assert.equal(error.code, 'UPSTREAM_HTTP_ERROR')
    assert.equal(error.retryAfterMs, 120000)
    const next = await request('/crawl', job('https://example.test/', { extraBlockStatuses: [] }))
    assert.equal(next.status, 504)
    assert.equal(((await next.json()) as { error: { code: string } }).error.code, 'CRAWL_DEADLINE_EXCEEDED')
    assert.equal(crawls, 1)
  } finally {
    await worker.close()
  }
})

await test('different request origins reuse the same worker and browser without configuration changes', async () => {
  const { worker, request } = await fixture()
  try {
    for (const origin of ['https://first.test', 'https://second.test', 'https://third.test']) {
      assert.equal((await request('/crawl', job(origin + '/page'))).status, 200)
    }
    const status = (await (await request('/status')).json()) as { completed: number; browserStarts: number }
    assert.equal(status.completed, 3)
    assert.equal(status.browserStarts, 1)
  } finally {
    await worker.close()
  }
})

await test('queued requests cannot replace or inherit the active crawl origin guard', async () => {
  const firstOrigin = 'https://first.test'
  const secondOrigin = 'https://second.test'
  let release!: () => void
  let started!: () => void
  const running = new Promise<void>((resolve) => {
    started = resolve
  })
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const guards: Array<(url: string) => void | Promise<void>> = []
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url, options) => {
        assert.ok(options?.navigationGuard)
        const guard = options.navigationGuard
        guards.push(guard)
        await guard(url)
        if (guards.length === 1) {
          started()
          await gate
          await assert.rejects(
            Promise.resolve().then(() => guard(secondOrigin)),
            /TARGET|allowedOrigins/,
          )
        } else {
          await assert.rejects(
            Promise.resolve().then(() => guard(firstOrigin)),
            /TARGET|allowedOrigins/,
          )
        }
        return resultFor(url)
      },
    }),
  })
  try {
    const first = request('/crawl', job(firstOrigin))
    await running
    const second = request('/crawl', job(secondOrigin))
    let queued = 0
    for (let i = 0; i < 50 && !queued; i++) {
      queued = ((await (await request('/status')).json()) as { queued: number }).queued
      if (!queued) await delay(10)
    }
    assert.equal(queued, 1)
    await assert.rejects(
      Promise.resolve().then(() => guards[0](secondOrigin)),
      /allowedOrigins/,
    )
    release()
    assert.equal((await first).status, 200)
    assert.equal((await second).status, 200)
    await assert.rejects(
      Promise.resolve().then(() => guards[0](firstOrigin)),
      { name: 'AbortError' },
    )
    await assert.rejects(
      Promise.resolve().then(() => guards[0](secondOrigin)),
      /allowedOrigins/,
    )
    const status = (await (await request('/status')).json()) as { browserStarts: number }
    assert.equal(status.browserStarts, 1)
  } finally {
    release()
    await worker.close()
  }
})

for (const denial of [403, 429, 406] as const) {
  await test(`${denial} Retry-After survives different request lists and worker restarts`, async () => {
    const directory = await mkdtemp(join(tmpdir(), 'worker-origins-'))
    let crawls = 0
    const options: Partial<WorkerOptions> = {
      statePath: join(directory, 'sites.json'),
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          crawls++
          throw new CrawlHttpError({
            status: () => denial,
            statusText: () => 'Access limited',
            url: () => url,
            headers: () => ({ 'retry-after': '120' }),
          })
        },
      }),
    }
    let current: Awaited<ReturnType<typeof fixture>> | undefined
    try {
      current = await fixture(options)
      const response = await current.request(
        '/crawl',
        job('https://example.test/', {
          extraBlockStatuses: denial === 406 ? [406] : [451],
        }),
      )
      assert.equal(response.status, 502)
      assert.equal(response.headers.get('retry-after'), '120')
      await current.worker.close()
      current = await fixture({
        ...options,
        checkVpn: async () => ({ ip: '192.0.2.2', country: getBrowserProfileCountry('Netherlands')! }),
      })
      for (const extraBlockStatuses of [undefined, [], [451]]) {
        const cooling: Response = await current.request(
          '/crawl',
          job('https://example.test/next', {
            allowedOrigins: ['https://another.test', 'https://example.test'],
            extraBlockStatuses,
          }),
        )
        assert.equal(cooling.status, 504)
        const error = ((await cooling.json()) as { error: { code: string; retryAfterMs: number } }).error
        assert.equal(error.code, 'CRAWL_DEADLINE_EXCEEDED')
        assert.ok(error.retryAfterMs > 0 && error.retryAfterMs <= 120000)
      }
      assert.equal(crawls, 1)
    } finally {
      await current?.worker.close()
      await rm(directory, { recursive: true, force: true })
    }
  })
}

for (const denial of [403, 406, 'challenge'] as const) {
  await test(`${denial} ends one crawl while queued jobs and later cron requests continue`, async () => {
    const directory = await mkdtemp(join(tmpdir(), 'worker-job-failure-'))
    let crawls = 0
    const order: string[] = []
    let release!: () => void
    let started!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    const running = new Promise<void>((resolve) => {
      started = resolve
    })
    const options: Partial<WorkerOptions> = {
      statePath: join(directory, 'sites.json'),
      challengeCooldownMs: 250,
      schedulerIntervalMs: 5,
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          order.push(url)
          if (++crawls === 1) {
            started()
            await gate
            if (denial === 'challenge') throw new CrawlContentError('SITE_CHALLENGE', url, 'Challenge')
            throw httpFailure(denial, url)
          }
          return resultFor(url)
        },
      }),
    }
    let current: Awaited<ReturnType<typeof fixture>> | undefined
    try {
      current = await fixture(options)
      const failed = current.request('/crawl', job('https://example.test/failed', { extraBlockStatuses: [406] }))
      await running
      const next = current.request('/crawl', job('https://example.test/next'))
      const other = current.request('/crawl', job('https://other.test/next'))
      let queued = 0
      for (let i = 0; i < 50 && queued < 2; i++) {
        queued = ((await (await current.request('/status')).json()) as { queued: number }).queued
        if (queued < 2) await delay(10)
      }
      assert.equal(queued, 2)
      release()
      const response = await failed
      assert.equal(response.status, denial === 'challenge' ? 422 : 502)
      assert.equal(
        ((await response.json()) as { error: { code: string } }).error.code,
        denial === 'challenge' ? 'SITE_CHALLENGE' : 'SITE_BLOCKED',
      )
      assert.equal((await next).status, 200)
      assert.equal((await other).status, 200)
      assert.equal(crawls, 3)
      if (denial === 'challenge') {
        assert.equal(response.headers.get('retry-after'), '1')
        assert.deepEqual(order, ['https://example.test/failed', 'https://other.test/next', 'https://example.test/next'])
      }
      const status = (await (await current.request('/status')).json()) as {
        browserStarts: number
        completed: number
        failed: number
      }
      assert.equal(status.browserStarts, 1)
      assert.equal(status.completed, 2)
      assert.equal(status.failed, 1)
      await current.worker.close()
      current = await fixture(options)
      assert.equal((await current.request('/crawl', job('https://example.test/later'))).status, 200)
      assert.equal(crawls, 4)
    } finally {
      release()
      await current?.worker.close()
      await rm(directory, { recursive: true, force: true })
    }
  })
}

await test('private worker accepts URLs without a token and reuses a bounded browser lifecycle', async () => {
  const { worker, request } = await fixture({ maxJobsPerBrowser: 2 })
  try {
    assert.equal((await request('/healthz')).status, 200)
    assert.equal((await request('/status')).status, 200)
    assert.equal(
      (await request('/crawl', job('https://not-allowed.test', { allowedOrigins: ['https://example.test'] }))).status,
      400,
    )
    assert.equal(
      (await request('/crawl', job('https://example.test', { proxyServer: 'http://evil.test' }))).status,
      400,
    )
    assert.equal((await request('/crawl', job('https://example.test', { timeoutMs: 0 }))).status, 400)
    for (let index = 0; index < 3; index += 1) {
      const response = await request('/crawl', job('https://example.test/'))
      assert.equal(response.status, 200)
      assert.equal(response.headers.get('content-type'), 'text/html; charset=utf-8')
      assert.equal(response.headers.get('x-content-type-options'), 'nosniff')
      assert.match(response.headers.get('content-security-policy') ?? '', /sandbox/)
      assert.equal(await response.text(), '<main>Fixture</main>')
    }
    const status = (await (await request('/status')).json()) as { completed: number; browserStarts: number }
    assert.equal(status.completed, 3)
    assert.equal(status.browserStarts, 2)
  } finally {
    await worker.close()
  }
})

await test('JSON metadata remains available when explicitly requested', async () => {
  const { worker, request } = await fixture()
  try {
    const response = await request('/crawl', job('https://example.test/'), { Accept: 'application/json' })
    assert.equal(response.status, 200)
    assert.match(response.headers.get('content-type') ?? '', /^application\/json/)
    const body = (await response.json()) as { content: string; status: number; finalUrl: string; elapsedMs: number }
    assert.equal(body.content, '<main>Fixture</main>')
    assert.equal(body.finalUrl, 'https://example.test/')
    assert.equal(body.status, 200)
    assert.equal(typeof body.elapsedMs, 'number')
  } finally {
    await worker.close()
  }
})

await test('private worker rejects public hostnames, browser-origin requests, and non-JSON submissions', async () => {
  let crawls = 0
  const { worker, origin, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls += 1
        return resultFor(url)
      },
    }),
  })
  try {
    const rejectedHeaders: Array<Record<string, string>> = [
      { Host: 'outside.example' },
      { Origin: 'https://outside.example' },
      { Origin: 'null' },
      { 'Sec-Fetch-Site': 'cross-site' },
    ]
    for (const headers of rejectedHeaders) {
      // fetch normalizes Host; use HTTP directly to exercise the actual wire header.
      const response = await new Promise<{ status: number; body: string }>((resolve, reject) => {
        const call = httpRequest(
          `${origin}/crawl`,
          {
            method: 'POST',
            headers: { 'Content-Type': 'application/json', ...headers },
          },
          (incoming) => {
            let body = ''
            incoming.setEncoding('utf8')
            incoming.on('data', (chunk: string) => {
              body += chunk
            })
            incoming.on('end', () => resolve({ status: incoming.statusCode!, body }))
            incoming.on('error', reject)
          },
        )
        call.on('error', reject)
        call.end(JSON.stringify(job('https://example.test/')))
      })
      assert.equal(response.status, 403)
      assert.equal((JSON.parse(response.body) as { error: { code: string } }).error.code, 'LOCAL_CLIENT_REQUIRED')
    }
    for (const contentType of ['text/plain', 'application/x-www-form-urlencoded', 'application/jsonp']) {
      assert.equal((await request('/crawl', job('https://example.test/'), { 'Content-Type': contentType })).status, 415)
    }
    assert.equal(crawls, 0)
  } finally {
    await worker.close()
  }
})

for (const scenario of ['readiness', 'pre-navigation', 'persistent failure', 'crawl deadline']) {
  await test(`dropped Gluetun status connection during a crawl (${scenario})`, async (t) => {
    const summaries: string[] = []
    t.mock.method(console, 'log', (message: string) => {
      summaries.push(message)
    })
    const root = await mkdtemp(join(tmpdir(), 'worker-control-'))
    t.after(() => rm(root, { recursive: true, force: true }))
    const keyPath = join(root, 'key')
    await writeFile(keyPath, 'a'.repeat(64))
    let drops = 0
    let reads = 0
    let verified = false
    const control = createServer((request, response) => {
      assert.equal(request.method, 'GET')
      assert.equal(request.url, '/v1/vpn/status')
      assert.equal(request.headers['x-api-key'], 'a'.repeat(64))
      assert.equal(request.headers.connection, 'close')
      reads++
      if (drops > 0) {
        drops--
        verified = false
        response.destroy()
        return
      }
      verified = true
      response.end('{"status":"running"}')
    })
    await new Promise<void>((resolve) => control.listen(0, '127.0.0.1', resolve))
    t.after(() => {
      control.close()
    })
    const address = control.address()
    assert.ok(address && typeof address !== 'string')
    const status = createTunnelStatus(3000, keyPath, (url, init) => {
      assert.ok(typeof url === 'string')
      return fetch(`http://127.0.0.1:${address.port}${new URL(url).pathname}`, init)
    })
    const metadata = new VpnMetadataCoordinator({
      observe: async () => ({
        healthy: (await status()) === 'running',
        providerIp: '192.0.2.1',
        countries: ['Estonia'],
        metadata: { public_ip: '192.0.2.1', country: 'Estonia' },
        version: 'fixture',
      }),
      request: async () => new Response('192.0.2.1'),
    })
    t.after(() => metadata.close())
    await metadata.check('browser')
    assert.equal(summaries.length, 0)
    if (scenario === 'readiness') drops = 1
    let release!: () => void
    const queued = new Promise<void>((resolve) => {
      release = resolve
    })
    const crawls: string[] = []
    let rotations = 0
    const f = await fixture({
      vpnRotation: { ...recoveryDefaults, enabled: true },
      onRecovery: async () => {
        rotations++
      },
      checkVpn: async (fresh, signal) => {
        if (drops) await queued
        const exit = await metadata.check('browser', fresh, signal)
        return { ip: exit.exitIp, country: getBrowserProfileCountry(exit.countryCode)! }
      },
      schedulerIntervalMs: 5,
      maxNavigationAttempts: 1,
      crawlDeadlineMs: scenario === 'crawl deadline' ? 200 : 4000,
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          assert.ok(verified)
          crawls.push(url)
          return resultFor(url)
        },
      }),
    })
    t.after(() => f.worker.close())
    if (scenario !== 'readiness') {
      for (let i = 0; i < 100 && !f.worker.browserStatus().ready; i++) await delay(5)
      assert.ok(f.worker.browserStatus().ready)
      drops = scenario === 'persistent failure' ? 4 : scenario === 'crawl deadline' ? 2 : 1
    }
    const url = 'https://fixture.test/catalog?item=27'
    const pending = f.request('/crawl', job(url))
    for (let i = 0; i < 100 && !f.worker.isBusy(); i++) await delay(5)
    release()
    const response = await pending
    if (scenario === 'persistent failure') {
      assert.equal(response.status, 503)
      assert.partialDeepStrictEqual(await response.json(), { error: { code: 'VPN_UNAVAILABLE' } })
      assert.match(metadata.snapshot('browser').failureReason ?? '', /Gluetun browser status read failed \(\w+\)/)
      assert.equal(metadata.snapshot('browser').verified, false)
      assert.deepEqual(crawls, [])
      assert.equal(reads, 7) // Two initial samples, readiness, then four failed reads.
    } else if (scenario === 'crawl deadline') {
      assert.equal(response.status, 504)
      assert.partialDeepStrictEqual(await response.json(), { error: { code: 'CRAWL_DEADLINE_EXCEEDED' } })
      await metadata.check('browser') // Let the shared observation finish after the deadline.
      assert.deepEqual(crawls, [])
    } else {
      assert.equal(response.status, 200, await response.text())
      assert.equal(reads, 5) // Two initial samples, readiness, pre-navigation and one retry.
      assert.deepEqual(crawls, [url])
      assert.equal(metadata.snapshot('browser').verified, true)
    }
    assert.equal(rotations, 0)
    assert.equal(summaries.length, 1)
    assert.match(summaries[0], /^Gluetun browser status read: /)
    const json = summaries[0].slice('Gluetun browser status read: '.length)
    const { firstSocketCode, elapsedMs, ...result } = JSON.parse(json) as {
      firstSocketCode: string
      elapsedMs: number
      [key: string]: unknown
    }
    const failed = scenario === 'persistent failure'
    assert.deepEqual(result, {
      outcome: failed ? 'failed' : 'success',
      tunnelStatus: failed ? null : 'running',
      retries: failed ? 3 : scenario === 'crawl deadline' ? 2 : 1,
    })
    assert.match(firstSocketCode, /^(UND_ERR_SOCKET|ECONNRESET|EPIPE)$/)
    assert.ok(Number.isInteger(elapsedMs) && elapsedMs > 0)
  })
}

await test('a VPN outage refuses jobs without touching the target', async () => {
  let healthy = true
  let crawls = 0
  const { worker, request } = await fixture({
    checkVpn: async () => {
      if (!healthy) throw new WorkerError('VPN_UNAVAILABLE', 'VPN unavailable')
      return { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
    },
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls += 1
        return resultFor(url)
      },
    }),
  })
  try {
    healthy = false
    const response = await request('/crawl', job('https://example.test/'))
    assert.equal(response.status, 503)
    assert.equal(crawls, 0)
    assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'VPN_UNAVAILABLE')
  } finally {
    await worker.close()
  }
})

await test('429 reports its effective cooldown immediately and does not navigate during that delay', async () => {
  for (const after of [undefined, '1', '120']) {
    let crawls = 0
    const { worker, request } = await fixture({
      createSession: async () => ({
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          crawls += 1
          throw httpFailure(429, url, after)
        },
      }),
    })
    try {
      const response = await request('/crawl', job('https://example.test/'))
      const seconds = after === '120' ? 120 : 60
      assert.equal(response.status, 502)
      assert.equal(response.headers.get('retry-after'), String(seconds))
      const error = ((await response.json()) as { error: { code: string; retryAfterMs: number } }).error
      assert.equal(error.code, 'SITE_RATE_LIMITED')
      assert.equal(error.retryAfterMs, seconds * 1000)
      const cooling = await request('/crawl', job('https://example.test/next'))
      assert.equal(cooling.status, 504)
      assert.equal(((await cooling.json()) as { error: { code: string } }).error.code, 'CRAWL_DEADLINE_EXCEEDED')
      assert.equal(crawls, 1)
    } finally {
      await worker.close()
    }
  }
})

await test('queue capacity and expiry bound work without sending expired requests', async () => {
  let release!: () => void
  let started!: () => void
  const running = new Promise<void>((resolve) => {
    started = resolve
  })
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  let crawls = 0
  const { worker, request } = await fixture({
    maxQueue: 1,
    queueTimeoutMs: 100,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url) => {
        crawls += 1
        started()
        await gate
        return resultFor(url)
      },
    }),
  })
  try {
    const first = request('/crawl', job('https://example.test/first'))
    await running
    const second = request('/crawl', job('https://example.test/second'))
    await delay(20)
    const third = await request('/crawl', job('https://example.test/third'))
    assert.equal(((await third.json()) as { error: { code: string } }).error.code, 'QUEUE_FULL')
    const expired = await second
    assert.equal(((await expired.json()) as { error: { code: string } }).error.code, 'QUEUE_TIMEOUT')
    release()
    assert.equal((await first).status, 200)
    assert.equal(crawls, 1)
  } finally {
    release()
    await worker.close()
  }
})

await test('request-specific 406 honors Retry-After for original and redirected origins without changing VPN', async () => {
  let calls = 0
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async () => {
        calls++
        throw new CrawlHttpError({
          status: () => 406,
          statusText: () => 'Not acceptable',
          url: () => 'https://redirect.example/page',
          headers: () => ({ 'retry-after': '120' }),
        })
      },
    }),
  })
  try {
    const denied = await request(
      '/crawl',
      job('https://example.test/', {
        allowedOrigins: ['https://example.test', 'https://redirect.example'],
        extraBlockStatuses: [406],
      }),
    )
    const data = (await denied.json()) as { error: { code: string; upstreamStatus: number; retryAfterMs: number } }
    assert.equal(data.error.code, 'SITE_BLOCKED')
    assert.equal(data.error.upstreamStatus, 406)
    assert.equal(data.error.retryAfterMs, 120000)
    for (const url of ['https://example.test/again', 'https://redirect.example/again']) {
      const response = await request('/crawl', job(url))
      assert.equal(response.status, 504)
      assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'CRAWL_DEADLINE_EXCEEDED')
    }
    assert.equal(calls, 1)
  } finally {
    await worker.close()
  }
})

await test('snapshot demand never invokes external VPN verification and retains worker access checks', async () => {
  let checks = 0
  const { worker, request } = await fixture({
    diagnostics: { enabled: true, pollIntervalMs: 1000 },
    checkVpn: async () => {
      checks++
      return { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
    },
  })
  try {
    const before = checks
    for (let i = 0; i < 5; i++) assert.equal((await request('/debug/snapshot')).status, 200)
    assert.equal(checks, before)
    assert.equal((await request('/debug/snapshot', undefined, { Origin: 'https://outside.example' })).status, 403)
    await request('/crawl', job('https://example.test/private?secret=password'))
    const snapshot = await (await request('/debug/snapshot')).text()
    assert.match(snapshot, /independentlyVerifiedExit/)
    assert.doesNotMatch(snapshot, /password|private|Fixture/)
    assert.ok(Buffer.byteLength(snapshot) <= 65536)
  } finally {
    await worker.close()
  }
  const disabled = await fixture()
  try {
    assert.equal((await disabled.request('/debug/snapshot')).status, 404)
  } finally {
    await disabled.worker.close()
  }
})

await test('resource cooldown persistence failures stop further jobs', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'worker-resource-state-'))
  const statePath = join(directory, 'sites.json')
  let crawls = 0
  const { worker, request } = await fixture({
    statePath,
    createSession: async () => ({
      connected: () => true,
      close: async () => {},
      crawl: async (url, options) => {
        crawls++
        await options?.onResourceError?.(httpFailure(429, 'https://assets.test/data', '60'))
        return resultFor(url)
      },
    }),
  })
  try {
    await mkdir(statePath)
    const response = await request('/crawl', job('https://example.test/'))
    assert.equal(response.status, 503)
    assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'STATE_UNAVAILABLE')
    const next = await request('/crawl', job('https://example.test/next'))
    assert.equal(next.status, 503)
    assert.equal(((await next.json()) as { error: { code: string } }).error.code, 'WORKER_UNAVAILABLE')
    assert.equal(crawls, 1)
  } finally {
    await worker.close()
    await rm(directory, { recursive: true, force: true })
  }
})

await test('worker shutdown closes HTTP connections even when browser cleanup rejects', async () => {
  const failure = new Error('Browser cleanup failed')
  const { worker, request } = await fixture({
    createSession: async () => ({
      connected: () => true,
      close: async () => {
        throw failure
      },
      crawl: async (url) => resultFor(url),
    }),
  })
  try {
    assert.equal((await request('/healthz')).status, 200)
    await assert.rejects(worker.close(), (error) => error === failure)
    assert.equal(worker.server.listening, false)
    await assert.rejects(request('/healthz'))
  } finally {
    worker.server.closeAllConnections()
    if (worker.server.listening) await new Promise<void>((resolve) => worker.server.close(() => resolve()))
  }
})

await test('automatic Windows/macOS browser replacement waits for active jobs to finish', async () => {
  for (const browserOs of [undefined, 'macos'] as const) {
    let country = 'Bulgaria'
    let ip = '192.0.2.1'
    let closes = 0
    const profiles: string[] = []
    let release!: () => void
    let started!: () => void
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    const running = new Promise<void>((resolve) => {
      started = resolve
    })
    const { worker, request } = await fixture({
      browserOs,
      diagnostics: { enabled: true, pollIntervalMs: 1000 },
      checkVpn: async () => ({ ip, country: getBrowserProfileCountry(country)! }),
      createSession: async (profile) => {
        profiles.push(profile.id)
        return {
          connected: () => true,
          close: async () => {
            closes++
          },
          crawl: async (url) => {
            if (url.endsWith('/active')) {
              started()
              await gate
            }
            return { ...resultFor(url), browserFingerprintProfile: profile }
          },
        }
      },
    })
    const os = browserOs ?? 'windows'
    try {
      assert.deepEqual(profiles, [os + '-bg'])
      await (await request('/debug/snapshot')).text()
      const active = request('/crawl', job('https://fixture.test/active'))
      await running
      country = 'Austria'
      ip = '192.0.2.2'
      for (const path of ['/status', '/healthz', '/debug/snapshot']) {
        const response = await request(path)
        assert.equal(response.status, 200)
        const status = (await response.json()) as {
          country?: string
          browserProfile?: { id: string }
          vpn?: { country: string }
        }
        if (path === '/status') assert.equal(status.country, 'Bulgaria')
        if (path === '/debug/snapshot') assert.equal(status.vpn?.country, 'Bulgaria')
        if (path !== '/healthz') assert.equal(status.browserProfile?.id, os + '-bg')
      }
      assert.deepEqual(profiles, [os + '-bg'])
      assert.equal(closes, 0)
      release()
      assert.equal((await active).status, 200)
      assert.equal((await request('/crawl', job('https://fixture.test/next'))).status, 200)
      assert.deepEqual(profiles, [os + '-bg', os + '-at'])
      assert.equal(closes, 1)
      ip = '192.0.2.3'
      assert.equal((await request('/crawl', job('https://fixture.test/same-country'))).status, 200)
      assert.deepEqual(profiles, [os + '-bg', os + '-at', os + '-at'])
      assert.equal(closes, 2)
      assert.equal((await request('/crawl', job('https://fixture.test/same-exit'))).status, 200)
      assert.equal(profiles.length, 3)
      const status = (await (await request('/status')).json()) as { browserProfile: unknown; exitIp: string }
      assert.equal(status.exitIp, ip)
      assert.deepEqual(status.browserProfile, { id: os + '-at', os, locale: 'de-AT', timezone: 'Europe/Vienna' })
    } finally {
      release()
      await worker.close()
    }
  }
})

await test('missing or inconsistent metadata returns structured 503 before target access and later jobs recover', async () => {
  let metadata: unknown = { public_ip: '192.0.2.1' }
  let healthy = true
  let crawls = 0
  let starts = 0
  const metadataCoordinator = new VpnMetadataCoordinator({
    timing: { ...vpnMetadataDefaults, ipifyIntervalMs: 1 },
    observe: async () => ({
      healthy,
      providerIp: '192.0.2.1',
      countries: ['Netherlands', 'Germany'],
      metadata,
      version: 'fixture',
    }),
    request: async () => new Response('192.0.2.1'),
  })
  const { worker, request } = await fixture({
    checkVpn: async (fresh, signal) => {
      const exit = await metadataCoordinator.check('browser', fresh, signal)
      return { ip: exit.exitIp, country: getBrowserProfileCountry(exit.countryCode)! }
    },
    createSession: async (profile) => {
      starts++
      return {
        connected: () => true,
        close: async () => {},
        crawl: async (url) => {
          crawls++
          return { ...resultFor(url), browserFingerprintProfile: profile }
        },
      }
    },
  })
  try {
    assert.equal(starts, 0)
    for (const value of [
      metadata,
      { public_ip: '192.0.2.2', country: 'Netherlands' },
      { public_ip: '192.0.2.1', country: 'Sweden' },
    ]) {
      metadata = value
      for (const path of ['/healthz', '/crawl']) {
        const response = await request(path, path === '/crawl' ? job('https://fixture.test/') : undefined)
        assert.equal(response.status, 503)
        const data = (await response.json()) as { error: { code: string; retryAfterMs: number | null } }
        assert.equal(data.error.code, 'VPN_UNAVAILABLE')
        assert.equal(data.error.retryAfterMs, null)
      }
    }
    assert.equal(crawls, 0)
    metadata = { public_ip: '192.0.2.1', country: 'Netherlands' }
    assert.equal((await request('/crawl', job('https://fixture.test/'))).status, 200)
    assert.equal((await request('/healthz')).status, 200)
    assert.equal(starts, 1)
    metadata = {}
    assert.equal((await request('/crawl', job('https://fixture.test/'))).status, 503)
    assert.equal(crawls, 1)
    healthy = false
    const outage = await request('/crawl', job('https://fixture.test/'))
    assert.equal(outage.status, 503)
    assert.equal(((await outage.json()) as { error: { code: string } }).error.code, 'VPN_UNAVAILABLE')
    healthy = true
    metadata = { public_ip: '192.0.2.1', country: 'Germany' }
    assert.equal((await request('/crawl', job('https://fixture.test/'))).status, 200)
    assert.equal(starts, 2)
    assert.equal(crawls, 2)
  } finally {
    await worker.close()
    await metadataCoordinator.close()
  }
})

await test('an initial VPN outage keeps the HTTP worker available for structured errors and automatic recovery', async () => {
  let healthy = false
  const { worker, request } = await fixture({
    checkVpn: async () => {
      if (!healthy) throw new WorkerError('VPN_UNAVAILABLE', 'VPN unavailable')
      return { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
    },
  })
  try {
    assert.equal((await request('/crawl', job('https://fixture.test/'))).status, 503)
    healthy = true
    assert.equal((await request('/crawl', job('https://fixture.test/'))).status, 200)
    assert.equal((await request('/healthz')).status, 200)
  } finally {
    await worker.close()
  }
})

await test('site cooldowns survive a new exit in the same country and a worker restart', async () => {
  const directory = await mkdtemp(join(tmpdir(), 'worker-exit-state-'))
  let ip = '192.0.2.1'
  let crawls = 0
  let starts = 0
  let closes = 0
  const options: Partial<WorkerOptions> = {
    statePath: join(directory, 'sites.json'),
    checkVpn: async () => ({ ip, country: getBrowserProfileCountry('Austria')! }),
    createSession: async (profile) => {
      starts++
      return {
        connected: () => true,
        close: async () => {
          closes++
        },
        crawl: async (url) => {
          crawls++
          if (new URL(url).hostname === 'denied.test') throw httpFailure(429, url, '120')
          return { ...resultFor(url), browserFingerprintProfile: profile }
        },
      }
    },
  }
  let current = await fixture(options)
  try {
    assert.equal((await current.request('/crawl', job('https://denied.test/'))).status, 502)
    assert.equal(crawls, 1)
    const before = (await (await current.request('/status')).json()) as { sites: unknown }
    ip = '192.0.2.2'
    assert.equal((await current.request('/crawl', job('https://other.test/'))).status, 200)
    assert.equal(starts, 2)
    assert.equal(closes, 1)
    assert.equal((await current.request('/crawl', job('https://denied.test/'))).status, 504)
    await current.worker.close()
    current = await fixture(options)
    const after = (await (await current.request('/status')).json()) as { sites: Record<string, unknown> }
    assert.deepEqual(
      after.sites['https://denied.test'],
      (before.sites as Record<string, unknown>)['https://denied.test'],
    )
    assert.equal((await current.request('/crawl', job('https://denied.test/'))).status, 504)
    assert.equal(crawls, 2)
  } finally {
    await current.worker.close()
    await rm(directory, { recursive: true, force: true })
  }
})

await test('status caps the site listing while retaining every active deadline', async (t) => {
  const directory = await mkdtemp(join(tmpdir(), 'worker-status-'))
  const path = join(directory, 'sites.json')
  const sites = Object.fromEntries(
    Array.from({ length: 150 }, (_, i) => [
      'https://site' + i + '.test',
      { retryAt: Date.now() + 60000, nextAt: 0, reason: 'rate-limited' },
    ]),
  )
  await writeFile(path, JSON.stringify({ version: 2, sites }))
  const f = await fixture({ statePath: path, crawlDeadlineMs: 200 })
  t.after(async () => {
    await f.worker.close()
    await rm(directory, { recursive: true, force: true })
  })
  const status = (await (await f.request('/status')).json()) as { coolingSites: number; sites: Record<string, unknown> }
  assert.equal(Object.keys(status.sites).length, 100)
  assert.equal(status.coolingSites, 150)
  assert.equal((await f.request('/crawl', job('https://site149.test/'))).status, 504)
})
