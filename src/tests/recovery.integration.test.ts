import assert from 'node:assert/strict'
import { createServer, type RequestListener } from 'node:http'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { gzipSync } from 'node:zlib'
import { test, type TestContext } from 'node:test'
import { Browser, Page, TimeoutError } from 'puppeteer'
import { getCliVersion } from '../chromler.ts'
import { createWorker, type WorkerOptions } from '../worker.ts'
import { recoveryDefaults } from '../operational-settings.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { createWorkerFixtureSession, waitForFixtureBrowser } from './worker-fixture.ts'
import { abortable } from '../deadline.ts'

const origin = 'https://rotation.example'
async function fixture(
  t: TestContext,
  handler: RequestListener,
  options: Partial<WorkerOptions> = {},
  networkIdleTimeoutMs = 1,
) {
  const site = createServer((request, response) => {
    if (request.url === '/favicon.ico') response.writeHead(204).end()
    else handler(request, response)
  })
  await new Promise<void>((resolve) => site.listen(0, '127.0.0.1', resolve))
  const address = site.address()
  assert.ok(address && typeof address !== 'string')
  const root = await mkdtemp(join(tmpdir(), 'recovery-http-'))
  const profiles: string[] = []
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    stopTunnel: async () => {},
    tunnelStopped: async () => true,
    tunnelHealthy: async () => true,
    minIntervalMs: 0,
    crawlDeadlineMs: 8000,
    queueTimeoutMs: 1000,
    statePath: join(root, 'policy.json'),
    schedulerIntervalMs: 10,
    vpnRotation: {
      ...recoveryDefaults,
      enabled: true,
      tunnelSettleMs: 1,
      controlTimeoutMs: 1,
      cycleTimeoutMs: 4000,
      reconnectTimeoutMs: 1000,
      cooldownMs: 20,
      pollIntervalMs: 5,
      reselectionDelayMs: 5,
      backoffMs: 20,
    },
    createSession: async (profile, diagnostics) => {
      profiles.push(profile.id)
      return createWorkerFixtureSession(new Map([[origin, `http://127.0.0.1:${address.port}`]]), {
        fingerprintProfile: profile,
        diagnostics,
        timing: options.browser,
        networkIdleTimeoutMs,
      })
    },
    ...options,
  })
  t.after(async () => {
    await worker.close()
    site.closeAllConnections()
    await new Promise<void>((resolve) => site.close(() => resolve()))
    await rm(root, { recursive: true, force: true })
  })
  await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
  const listener = worker.server.address()
  assert.ok(listener && typeof listener !== 'string')
  const endpoint = `http://127.0.0.1:${listener.port}`
  return {
    worker,
    profiles,
    request: (path: string, signal?: AbortSignal, statuses: number[] = [406], accept = 'application/json') =>
      fetch(endpoint + '/crawl', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Accept: accept },
        body: JSON.stringify({ url: origin + path, allowedOrigins: [origin], extraBlockStatuses: statuses }),
        signal,
      }),
    status: () => fetch(endpoint + '/status'),
    snapshot: () => fetch(endpoint + '/debug/snapshot'),
  }
}

await test(
  'one HTTP request survives rotation; queued jobs exclude recovery from ordinary waiting',
  { timeout: 15000 },
  async (t) => {
    let requests = 0
    let changes = 0
    let ip = '192.0.2.1'
    let entered!: () => void
    let release!: () => void
    const reconnecting = new Promise<void>((resolve) => {
      entered = resolve
    })
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    t.after(() => release())
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        if (requests === 1) response.writeHead(406).end('Fixture denial')
        else response.writeHead(200, { 'Content-Type': 'text/html' }).end('<main>Recovered content</main>')
      },
      {
        checkVpn: async () => ({
          ip,
          country: getBrowserProfileCountry(ip === '192.0.2.1' ? 'Netherlands' : 'Czech Republic')!,
        }),
        reconnect: async (signal) => {
          changes++
          entered()
          await abortable(gate, signal)
          ip = '192.0.2.2'
        },
      },
    )
    const first = f.request('/original')
    await Promise.race([
      reconnecting,
      first.then(async (response) => {
        assert.fail(
          'Crawl ended before recovery: ' +
            JSON.stringify(await response.clone().json()) +
            ' ' +
            JSON.stringify(await (await f.status()).json()),
        )
      }),
    ])
    const second = f.request('/queued', undefined, [])
    const status = (await (await f.status()).json()) as { recovery: { phase: string }; ready: boolean }
    assert.equal(status.recovery.phase, 'recovering')
    assert.equal(status.ready, false)
    await delay(1100)
    release()
    const responses = await Promise.all([first, second])
    for (const response of responses) {
      assert.equal(response.status, 200)
      assert.match(((await response.json()) as { content: string }).content, /Recovered content/)
    }
    assert.equal(changes, 1)
    assert.equal(requests, 3)
    assert.deepEqual(f.profiles, ['windows-nl', 'windows-cz'])
  },
)

for (const accept of ['application/json', 'image/png']) {
  await test(
    `one accepted request preserves the image response contract after recovery: ${accept}`,
    { timeout: 15000 },
    async (t) => {
      const png = Buffer.from(
        'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a2ioAAAAASUVORK5CYII=',
        'base64',
      )
      let requests = 0
      let ip = '192.0.2.1'
      const f = await fixture(
        t,
        (_request, response) => {
          requests++
          if (requests === 1) response.writeHead(406).end('Fixture denial')
          else response.writeHead(200, { 'Content-Type': 'image/png' }).end(png)
        },
        {
          checkVpn: async () => ({ ip, country: getBrowserProfileCountry('Netherlands')! }),
          reconnect: async () => {
            ip = '192.0.2.2'
          },
        },
      )
      const response = await f.request('/image', undefined, [406], accept)
      assert.equal(response.status, 200)
      if (accept === 'application/json') {
        const result = (await response.json()) as { content: string; encoding: string; contentType: string }
        assert.equal(result.encoding, 'base64')
        assert.equal(result.contentType, 'image/png')
        assert.deepEqual(Buffer.from(result.content, 'base64'), png)
      } else {
        assert.equal(response.headers.get('content-type'), 'image/png')
        assert.equal(response.headers.get('content-disposition'), 'attachment')
        assert.deepEqual(Buffer.from(await response.arrayBuffer()), png)
      }
      assert.equal(requests, 2)
    },
  )
}

await test('POST /crawl renders HTML with an empty reason phrase without retrying', { timeout: 15000 }, async (t) => {
  const requests: string[] = []
  const html = '<main></main><script>document.querySelector("main").textContent = "Ready"</script>'
  const f = await fixture(t, (req, res) => {
    requests.push(req.url!)
    res.setHeader('Content-Type', 'text/html')
    if (req.url === '/gzip') res.writeHead(200, '', { 'Content-Encoding': 'gzip' }).end(gzipSync(html))
    else res.writeHead(200, '', { 'Content-Length': Buffer.byteLength(html) }).end(html)
  })
  const paths = ['/fixed', '/gzip']
  for (const path of paths) {
    const response = await f.request(path)
    const body = (await response.json()) as { content: string; status: number }
    assert.equal(response.status, 200, JSON.stringify(body))
    assert.equal(body.status, 200)
    assert.match(body.content, /<main>Ready<\/main>/)
  }
  assert.deepEqual(requests, paths)
})

await test('an empty reason phrase preserves the upstream error and Retry-After', { timeout: 10000 }, async (t) => {
  const f = await fixture(t, (_req, res) => {
    res.writeHead(520, '', { 'Content-Type': 'text/html', 'Retry-After': '120' }).end('<main>Unavailable</main>')
  })
  const response = await f.request('/unavailable')
  assert.equal(response.status, 502)
  assert.partialDeepStrictEqual(await response.json(), {
    error: { code: 'UPSTREAM_HTTP_ERROR', upstreamStatus: 520, upstreamStatusText: '', retryAfterMs: 120000 },
  })
})

await test(
  'a blocked HTML read retries the accepted job before its total deadline without VPN recovery',
  { timeout: 15000 },
  async (t) => {
    const requests: number[] = []
    let reselections = 0
    const f = await fixture(
      t,
      (_request, response) => {
        requests.push(Date.now())
        response.writeHead(200, { 'Content-Type': 'text/html' }).end(
          '<!doctype html><html><body><main>Recovered content</main>' +
            (requests.length === 1
              ? `<script>
                const getter = Object.getOwnPropertyDescriptor(Node.prototype, 'childNodes').get;
                Object.defineProperty(document, 'childNodes', {get() {
                  const until = performance.now() + 6000;
                  while (performance.now() < until) {}
                  return getter.call(this);
                }});
              </script>`
              : '') +
            '</body></html>',
        )
      },
      {
        crawlDeadlineMs: 4000,
        maxNavigationAttempts: 2,
        processingAllowanceMs: 4000,
        minIntervalMs: 200,
        browser: { documentTimeoutMs: 250, retryDelayMs: 100 },
        reconnect: async () => {
          reselections++
        },
      },
    )
    const response = await f.request('/blocked-read', undefined, [])
    assert.equal(response.status, 200)
    assert.match(await response.text(), /Recovered content/)
    assert.equal(requests.length, 2)
    assert.ok(requests[1] - requests[0] >= 200, 'retry preserves origin spacing')
    assert.equal(reselections, 0)
    assert.equal(f.profiles.length, 1, 'a timed-out HTML read does not restart the browser')
  },
)

await test(
  'a failed HTML read returns its original timeout and the successful upstream response',
  { timeout: 10000 },
  async (t) => {
    const f = await fixture(
      t,
      (_request, response) => {
        response.writeHead(200, { 'Content-Type': 'text/html' }).end(`<!doctype html><html><body><script>
      const getter = Object.getOwnPropertyDescriptor(Node.prototype, 'childNodes').get;
      Object.defineProperty(document, 'childNodes', {get() {
        const until = performance.now() + 5000;
        while (performance.now() < until) {}
        return getter.call(this);
      }});
    </script></body></html>`)
      },
      { maxNavigationAttempts: 1, browser: { documentTimeoutMs: 250 } },
    )
    const response = await f.request('/failed-read', undefined, [])
    assert.equal(response.status, 502)
    assert.partialDeepStrictEqual(await response.json(), {
      error: {
        phase: 'initial-content',
        upstreamStatus: 200,
        upstreamStatusText: 'OK',
        code: 'CRAWL_FAILED',
        message: 'HTML read exceeded 250 ms',
        retryAfterMs: null,
        originalError: { name: 'TimeoutError', message: 'HTML read exceeded 250 ms' },
      },
    })
  },
)

await test('a Page.navigate timeout retries the original URL after a redirect', { timeout: 15000 }, async (t) => {
  const original = '/catalog?item=27'
  const requests: string[] = []
  let reselections = 0
  const f = await fixture(
    t,
    (request, response) => {
      requests.push(request.url!)
      if (request.url === original) {
        response.writeHead(302, { Location: '/slow.json', 'Cache-Control': 'no-store' }).end()
      } else if (requests.length > 2) {
        response.writeHead(200, { 'Content-Type': 'application/json' }).end('{"ok":true}')
      }
    },
    {
      navigationTimeoutMs: 4000,
      maxNavigationAttempts: 2,
      browser: { protocolTimeoutMs: 1000, retryDelayMs: 10 },
      reconnect: async () => {
        reselections++
      },
    },
  )
  await waitForFixtureBrowser(f.worker)
  const response = await f.request(original, undefined, [])
  const body = (await response.json()) as { content: string }
  assert.equal(response.status, 200, JSON.stringify(body))
  assert.match(body.content, /"ok":true/)
  assert.deepEqual(requests, [original, '/slow.json', original, '/slow.json'])
  assert.equal(reselections, 0)
  assert.equal(f.profiles.length, 1)
  const { lastSuccessfulCrawl } = (await (await f.status()).json()) as {
    lastSuccessfulCrawl: { failedAttempts: { elapsedMs: number; phase: string }[] }
  }
  assert.equal(lastSuccessfulCrawl.failedAttempts.length, 1)
  const [failed] = lastSuccessfulCrawl.failedAttempts
  assert.equal(failed.phase, 'navigation')
  assert.ok(failed.elapsedMs >= 950 && failed.elapsedMs < 4000)
})

await test(
  'failed attempt history distinguishes navigation and a stalled response body',
  { timeout: 12000 },
  async (t) => {
    let requests = 0
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        if (requests === 2) response.writeHead(200, { 'Content-Type': 'text/html' }).write('<!doctype html><html>')
        if (requests === 3) response.writeHead(200, { 'Content-Type': 'image/png' }).write(Buffer.from([0x89, 0x50]))
      },
      { navigationTimeoutMs: 1000, maxNavigationAttempts: 3, browser: { retryDelayMs: 1 } },
    )
    const response = await f.request('/partial-response', undefined, [])
    assert.equal(response.status, 502)
    const { error } = (await response.json()) as {
      error: { phase: string; failedAttempts: Array<{ phase: string; elapsedMs: number; upstreamStatus?: number }> }
    }
    assert.equal(error.phase, 'response-body')
    assert.deepEqual(
      error.failedAttempts.map(({ phase, upstreamStatus }) => [phase, upstreamStatus]),
      [
        ['navigation', undefined],
        ['navigation', 200],
        ['response-body', 200],
      ],
    )
    assert.ok(error.failedAttempts.every(({ elapsedMs }) => elapsedMs >= 950))
    assert.equal(requests, 3)
  },
)

function stallBrowserTarget(t: TestContext, shouldStall: (browser: Browser) => boolean) {
  // oxlint-disable-next-line typescript/unbound-method -- Exercise Puppeteer's own timeout with its browser receiver.
  const waitForTarget = Browser.prototype.waitForTarget
  t.mock.method(
    Browser.prototype,
    'waitForTarget',
    function (this: Browser, ...args: Parameters<typeof waitForTarget>) {
      return shouldStall(this)
        ? waitForTarget.call(this, () => false, { timeout: 25 })
        : waitForTarget.apply(this, args)
    },
  )
}

await test('a replacement launch timeout consumes the final request attempt', { timeout: 10000 }, async (t) => {
  let initial: Browser | undefined
  const replacements = new Set<Browser>()
  stallBrowserTarget(t, (browser) => {
    initial ??= browser
    if (browser !== initial) replacements.add(browser)
    return browser !== initial || browser.browserContexts().some((context) => context.id)
  })
  const f = await fixture(t, () => assert.fail('target reached before a page existed'), {
    maxNavigationAttempts: 2,
    exitVerification: { statusIntervalMs: 25 },
    browser: { retryDelayMs: 100 },
  })
  const response = await f.request('/form', undefined, [])
  assert.equal(response.status, 502)
  const { error } = (await response.json()) as { error: { failedAttempts: Array<{ phase: string }> } }
  assert.partialDeepStrictEqual(error, {
    code: 'CRAWL_FAILED',
    phase: 'browser-readiness',
    originalError: { name: 'TimeoutError', message: 'Timed out after waiting 25ms' },
  })
  assert.deepEqual(
    error.failedAttempts.map(({ phase }) => phase),
    ['page-creation', 'browser-readiness'],
  )
  assert.equal(replacements.size, 1)
})

await test(
  'a deadline while queued for browser startup returns the last launch error',
  { timeout: 10000 },
  async (t) => {
    let stall = true
    stallBrowserTarget(t, () => stall)
    let requests = 0
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        response.end('<main>Fixture</main>')
      },
      {
        crawlDeadlineMs: 2000,
        navigationTimeoutMs: 1000,
        maxRequestTimeoutMs: 1000,
        processingAllowanceMs: 100,
      },
    )
    const response = await f.request('/form', undefined, [])
    assert.equal(response.status, 504)
    const { error } = (await response.json()) as { error: Record<string, unknown> }
    assert.partialDeepStrictEqual(error, {
      code: 'CRAWL_DEADLINE_EXCEEDED',
      phase: 'browser-readiness',
      originalError: { name: 'TimeoutError', message: 'Timed out after waiting 25ms' },
    })
    assert.equal(error.failedAttempts, undefined)
    assert.equal(error.upstreamStatus, undefined)
    assert.equal(requests, 0)
    stall = false
    assert.equal((await f.request('/form', undefined, [])).status, 200)
    assert.equal(requests, 1)
  },
)

await test('the total deadline includes the active navigation after an earlier 503', { timeout: 10000 }, async (t) => {
  let requests = 0
  const f = await fixture(
    t,
    (_request, response) => {
      if (++requests === 1) response.writeHead(503).end()
      else response.writeHead(200, { 'Content-Type': 'text/html' }).write('<html>')
    },
    {
      navigationTimeoutMs: 2000,
      maxRequestTimeoutMs: 2000,
      processingAllowanceMs: 100,
      crawlDeadlineMs: 2400,
      browser: { retryDelayMs: 800 },
    },
  )
  await waitForFixtureBrowser(f.worker)
  const response = await f.request('/form', undefined, [])
  assert.equal(response.status, 504)
  const { error } = (await response.json()) as {
    error: { failedAttempts: Array<{ phase: string; elapsedMs: number; upstreamStatus?: number }> }
  }
  assert.partialDeepStrictEqual(error, {
    code: 'CRAWL_DEADLINE_EXCEEDED',
    phase: 'navigation',
    upstreamStatus: 200,
    upstreamStatusText: 'OK',
  })
  assert.deepEqual(
    error.failedAttempts.map(({ phase, upstreamStatus }) => [phase, upstreamStatus]),
    [
      ['navigation', 503],
      ['navigation', 200],
    ],
  )
  assert.ok(error.failedAttempts[1].elapsedMs > 0)
  assert.equal(requests, 2)
})

await test('a failed page close retires the browser before the retry', { timeout: 10000 }, async (t) => {
  const f = await fixture(t, (_request, response) => response.end('<main>Fixture</main>'), {
    maxNavigationAttempts: 2,
    browser: { retryDelayMs: 1 },
  })
  let attempts = 0
  const result = await f.worker.submit(
    {
      url: origin + '/failed-page-close',
      timeoutMs: 2000,
      allowedOrigins: new Set([origin]),
      extraBlockStatuses: new Set(),
      onPageReady: async (page) => {
        if (++attempts !== 1) return
        t.mock.method(page, 'close', async () => {
          throw new Error('Protocol error (Target.closeTarget): fixture target remains open')
        })
        throw new TimeoutError('Fixture page-ready timeout')
      },
    },
    new AbortController().signal,
  )
  assert.equal(result.status, 200)
  assert.equal(attempts, 2)
  assert.equal(f.profiles.length, 2)
})

await test('the attempt deadline during DOM readiness preserves that phase', { timeout: 10000 }, async (t) => {
  // oxlint-disable-next-line typescript/unbound-method -- The mock calls the original with its page receiver.
  const waitForFunction = Page.prototype.waitForFunction
  type WaitForFunctionArgs = Parameters<typeof waitForFunction>
  t.mock.method(Page.prototype, 'waitForFunction', function (this: Page, ...args: WaitForFunctionArgs) {
    if (args[0] === "document.readyState === 'complete'")
      return waitForFunction.call(this, 'false', { ...args[1], timeout: 10000 })
    return waitForFunction.apply(this, args)
  })
  const f = await fixture(t, (_request, response) => response.end('<main>Fixture</main>'), {
    navigationTimeoutMs: 1000,
    processingAllowanceMs: 200,
    maxNavigationAttempts: 1,
  })
  const response = await f.request('/dom-deadline', undefined, [])
  assert.equal(response.status, 502)
  const { error } = (await response.json()) as {
    error: { failedAttempts: Array<{ phase: string; elapsedMs: number; upstreamStatus?: number }> }
  }
  assert.partialDeepStrictEqual(error, { phase: 'dom-ready', upstreamStatus: 200 })
  assert.equal(error.failedAttempts.length, 1)
  assert.partialDeepStrictEqual(error.failedAttempts[0], { phase: 'dom-ready', upstreamStatus: 200 })
  assert.ok(error.failedAttempts[0].elapsedMs >= 1150)
})

await test(
  'a settlement deadline preserves its timeout cause and retries within the original job budget',
  { timeout: 10000 },
  async (t) => {
    let requests = 0
    let settlements = 0
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        response.writeHead(200).end('<main>Fixture</main>')
      },
      { maxNavigationAttempts: 2, processingAllowanceMs: 10, browser: { retryDelayMs: 1 } },
    )
    const result = await f.worker.submit(
      {
        url: origin + '/settle',
        timeoutMs: 1000,
        allowedOrigins: new Set([origin]),
        extraBlockStatuses: new Set(),
        onPageReady: async (page) => {
          if (++settlements === 1) await page.waitForFunction('false', { timeout: 10000 })
        },
      },
      new AbortController().signal,
    )
    assert.equal(result.status, 200)
    assert.equal(requests, 2)
    assert.equal(settlements, 2)
  },
)

await test(
  'disconnecting a denied job does not cancel recovery needed by the next job',
  { timeout: 15000 },
  async (t) => {
    let requests = 0
    let ip = '192.0.2.1'
    let entered!: () => void
    let release!: () => void
    const reconnecting = new Promise<void>((resolve) => {
      entered = resolve
    })
    const gate = new Promise<void>((resolve) => {
      release = resolve
    })
    t.after(() => release())
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        response.writeHead(requests === 1 ? 406 : 200).end(requests === 1 ? 'Fixture denial' : '<main>Next job</main>')
      },
      {
        checkVpn: async () => ({ ip, country: getBrowserProfileCountry('Netherlands')! }),
        reconnect: async (signal) => {
          entered()
          await abortable(gate, signal)
          ip = '192.0.2.2'
        },
      },
    )
    const cancellation = new AbortController()
    const first = f.request('/cancelled', cancellation.signal).catch((error: unknown) => error)
    await reconnecting
    cancellation.abort()
    const outcome = await first
    assert.ok(outcome instanceof Error)
    const second = f.request('/next', undefined, [])
    release()
    assert.equal((await second).status, 200)
    assert.equal(requests, 2, 'the disconnected original URL is not retried')
  },
)

await test(
  'response-triggered recovery ends at the configured navigation attempt limit',
  { timeout: 15000 },
  async (t) => {
    let requests = 0
    let changes = 0
    let address = 1
    const f = await fixture(
      t,
      (_request, response) => {
        requests++
        response.writeHead(406).end('Fixture denial')
      },
      {
        maxNavigationAttempts: 2,
        checkVpn: async () => ({ ip: '192.0.2.' + address, country: getBrowserProfileCountry('Netherlands')! }),
        reconnect: async () => {
          changes++
          address++
        },
      },
    )
    const response = await f.request('/limited')
    assert.equal(response.status, 502)
    assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'SITE_BLOCKED')
    assert.equal(requests, 2)
    assert.ok(changes >= 1 && changes <= 2)
  },
)

await test('a 522 challenge ends the job and records only a valid main-document Ray ID', async (t) => {
  const ray = '0123456789abcdef-AMS'
  let hits = 0
  const f = await fixture(
    t,
    (_req, res) => {
      hits++
      res
        .writeHead(522, {
          'cf-mitigated': 'challenge',
          'cf-ray': ray,
          'Set-Cookie': 'session=private-value',
        })
        .end('private-body')
    },
    { diagnostics: { enabled: true, pollIntervalMs: 5000 } },
  )
  await (await f.snapshot()).text()
  const response = await f.request('/challenge?private-path', undefined, [522])
  const body = await response.text()
  assert.equal(response.status, 422)
  assert.equal(response.headers.get('retry-after'), '60')
  assert.partialDeepStrictEqual(JSON.parse(body), {
    error: {
      code: 'SITE_CHALLENGE',
      retryAfterMs: 60000,
      upstreamStatus: 522,
      cfRay: ray,
      failedAttempts: [{ upstreamStatus: 522, cfRay: ray }],
    },
  })
  const diagnostics = await (await f.snapshot()).text()
  assert.partialDeepStrictEqual(JSON.parse(diagnostics), {
    latest: { outcome: { code: 'SITE_CHALLENGE', cfRay: ray } },
  })
  assert.doesNotMatch(body + diagnostics, /private-/)
  assert.equal(hits, 1)
  assert.partialDeepStrictEqual(await (await f.status()).json(), { coolingSites: 1, recovery: { reselections: 0 } })
})

await test('each failed 522 has its own Ray ID and malformed values are omitted', async (t) => {
  let hits = 0
  const f = await fixture(
    t,
    (_req, res) => {
      hits++
      res.writeHead(522, { 'cf-ray': hits === 1 ? '0123456789abcdef' : 'private-value' }).end('Timeout')
    },
    { maxNavigationAttempts: 2, browser: { retryDelayMs: 5 } },
  )
  const response = await f.request('/unavailable', undefined, [])
  assert.equal(response.status, 502)
  const body = await response.text()
  assert.doesNotMatch(body, /private-value/)
  const { error } = JSON.parse(body) as { error: { cfRay?: string; failedAttempts: { cfRay?: string }[] } }
  assert.equal(error.cfRay, undefined)
  assert.deepEqual(
    error.failedAttempts.map((a) => a.cfRay),
    ['0123456789abcdef', undefined],
  )
  assert.equal(hits, 2)
})

await test('challenge markup on an error document ends the request before retry or recovery', async (t) => {
  let requests = 0
  let changes = 0
  const f = await fixture(
    t,
    (_req, res) => {
      requests++
      res
        .writeHead(503, { 'Content-Type': 'text/html', 'Retry-After': '60' })
        .end('<title>Verify you are human</title>')
    },
    {
      stopTunnel: async () => {
        changes++
      },
    },
  )
  const response = await f.request('/challenge', undefined, [503])
  const result = (await response.json()) as { error: { code: string } }
  assert.equal(result.error.code, 'SITE_CHALLENGE')
  assert.equal(response.headers.get('retry-after'), '60')
  assert.equal(requests, 1)
  assert.equal(changes, 0)
})

await test('an old rejected exit cannot authorize rotation on a later request', async (t) => {
  let requests = 0
  let changes = 0
  let ip = '192.0.2.1'
  const f = await fixture(
    t,
    (_req, res) => {
      requests++
      res.writeHead(406).end('fixture')
    },
    {
      maxNavigationAttempts: 1,
      reconnect: async () => {
        ip = '192.0.2.2'
        changes++
      },
      checkVpn: async () => ({ ip, country: getBrowserProfileCountry('Netherlands')! }),
    },
  )
  assert.equal((await f.request('/first')).status, 502)
  for (let i = 0; i < 200; i++) {
    const status = (await (await f.status()).json()) as { ready: boolean }
    if (changes && status.ready) break
    await delay(10)
  }
  assert.equal(changes, 1)
  ip = '192.0.2.1'
  const next = await f.request('/later', undefined, [503])
  assert.equal(((await next.json()) as { error: { code: string } }).error.code, 'VPN_EXIT_REJECTED')
  assert.equal(requests, 1)
  assert.equal(changes, 1)
})

await test('a permitted redirect waits on its original request and persists Retry-After before release', async (t) => {
  let issued!: () => void
  const redirectIssued = new Promise<void>((resolve) => {
    issued = resolve
  })
  let first = 0
  let next = 0
  const f = await fixture(t, (req, res) => {
    if (req.url === '/redirect') {
      first = Date.now()
      issued()
      res.writeHead(302, { Location: '/done', 'Retry-After': '1' }).end()
    } else {
      next = Date.now()
      res.end('<main>done</main>')
    }
  })
  const pending = f.request('/redirect', undefined, [])
  await Promise.race([redirectIssued, pending.then(() => assert.ok(first, 'Expected a redirect'))])
  let retryAt = 0
  while (!retryAt && Date.now() < first + 1000) {
    const status = (await (await f.status()).json()) as { sites: Record<string, { retryAt: number }> }
    retryAt = status.sites[origin]?.retryAt ?? 0
    if (!retryAt) await delay(10)
  }
  assert.ok(retryAt >= first + 1000)
  assert.equal(next, 0)
  assert.equal((await pending).status, 200)
  assert.ok(next - first >= 1000)
})

for (const [status, configured] of [
  [401, false],
  [406, true],
  [503, true],
] as const) {
  await test(
    `stalled HTTP ${status} stops after the headers without authorizing recovery`,
    { timeout: 10000 },
    async (t) => {
      let requests = 0
      let changes = 0
      const f = await fixture(
        t,
        (_req, res) => {
          requests++
          res.writeHead(status, { 'Content-Type': 'text/html' }).flushHeaders()
        },
        {
          maxNavigationAttempts: 2,
          navigationTimeoutMs: 1000,
          stopTunnel: async () => {
            changes++
          },
        },
      )
      const response = await f.request('/stalled', undefined, configured ? [status] : [])
      assert.equal(response.status, 502)
      assert.partialDeepStrictEqual(await response.json(), {
        error: { code: configured ? 'SITE_BLOCKED' : 'UPSTREAM_HTTP_ERROR', upstreamStatus: status },
      })
      assert.equal(requests, 1)
      assert.equal(changes, 0)
    },
  )
}

for (const [status, later] of [
  [401, false],
  [401, true],
  [406, true],
] as const) {
  await test(
    `attempt timeout preserves a stalled ${status} on the ${later ? 'later' : 'initial'} document`,
    { timeout: 10000 },
    async (t) => {
      let starts = 0
      let denials = 0
      let changes = 0
      const f = await fixture(
        t,
        (req, res) => {
          res.setHeader('Cache-Control', 'no-store')
          res.setHeader('Content-Type', 'text/html')
          if (req.url === '/start') {
            starts++
            res.end('<main>Loading</main><script>setTimeout(() => location.replace("/denied"), 75)</script>')
          } else {
            denials++
            res.writeHead(status).flushHeaders()
          }
        },
        {
          maxNavigationAttempts: 2,
          navigationTimeoutMs: 1000,
          processingAllowanceMs: later ? 500 : 1,
          stopTunnel: async () => {
            changes++
          },
        },
        500,
      )
      const response = await f.request(later ? '/start' : '/denied')
      assert.equal(response.status, 502)
      assert.partialDeepStrictEqual(await response.json(), {
        error: { code: status === 401 ? 'UPSTREAM_HTTP_ERROR' : 'SITE_BLOCKED', upstreamStatus: status },
      })
      assert.equal(starts, later ? 1 : 0)
      assert.equal(denials, 1)
      assert.equal(changes, 0)
    },
  )
}

await test(
  'interrupted transfers never publish content or authorize a tunnel change',
  { timeout: 20000 },
  async (t) => {
    const requests: string[] = []
    let changes = 0
    const f = await fixture(
      t,
      (req, res) => {
        const path = req.url!
        requests.push(path)
        if (path === '/start') {
          res.setHeader('content-type', 'text/html')
          res.end('<main>Loading</main><script>setTimeout(() => location.replace("/later"), 50)</script>')
          return
        }
        const bytes = Buffer.from('<main>Fixture</main>')
        res.setHeader('Content-Type', path.includes('image') ? 'image/png' : 'text/html')
        if (path.includes('gzip')) res.setHeader('Content-Encoding', 'gzip')
        if (path === '/later') res.setHeader('Retry-After', '90')
        res.writeHead(
          path.includes('success') ? 200 : 406,
          path.includes('length') ? { 'Content-Length': 10000 } : { 'Transfer-Encoding': 'chunked' },
        )
        res.write(path.includes('gzip') ? gzipSync(bytes) : bytes)
        setTimeout(() => res.destroy(), 50)
      },
      {
        maxNavigationAttempts: 2,
        stopTunnel: async () => {
          changes++
        },
        reconnect: async () => {
          changes++
        },
      },
      400,
    )
    const paths = ['/success', '/success-image', '/denial', '/image-gzip', '/gzip-length', '/start']
    for (const path of paths) {
      const response = await f.request(path)
      const body = await response.json()
      assert.equal(response.status, 422, JSON.stringify(body))
      assert.partialDeepStrictEqual(body, {
        error: {
          code: 'CONTENT_MISMATCH',
          upstreamStatus: path.includes('success') ? 200 : 406,
          retryAfterMs: path === '/start' ? 90000 : null,
        },
      })
      assert.equal(changes, 0)
    }
    assert.deepEqual(requests, [...paths, '/later'])
    const status = (await (await f.status()).json()) as { sites: Record<string, { retryAt: number }> }
    assert.ok(status.sites[origin].retryAt > Date.now() + 80000)
  },
)

await test('a 522 retry waits for the server without changing the browser VPN', async (t) => {
  const hits: number[] = []
  const f = await fixture(
    t,
    (_req, res) => {
      hits.push(Date.now())
      if (hits.length === 1)
        return res.writeHead(522, { 'Content-Type': 'text/html', 'Retry-After': '1' }).end('<main>Timeout</main>')
      return res.writeHead(200, { 'Content-Type': 'text/html' }).end('<main>Ready</main>')
    },
    { maxNavigationAttempts: 2, browser: { retryDelayMs: 5 } },
  )
  const response = await f.request('/retry', undefined, [])
  assert.equal(response.status, 200)
  assert.equal(hits.length, 2)
  assert.ok(hits[1] - hits[0] >= 1000)
  assert.partialDeepStrictEqual(await (await f.status()).json(), { browserStarts: 1, recovery: { reselections: 0 } })
})

await test('status separates upstream latency from retry waits after a successful raw image crawl', async (t) => {
  let hits = 0
  const f = await fixture(t, (req, res) => {
    if (req.url === '/missing') {
      res.writeHead(404).end('Missing')
      return
    }
    if (++hits === 1) {
      res.writeHead(522, { 'Content-Type': 'text/html', 'Retry-After': '1', 'cf-ray': '0123456789abcdef-AMS' })
      res.end('<main>Timeout</main>')
    } else {
      setTimeout(() => res.writeHead(200, { 'Content-Type': 'image/jpeg' }).end('image fixture'), 100)
    }
  })
  assert.partialDeepStrictEqual(await (await f.status()).json(), { lastSuccessfulCrawl: null })
  const response = await f.request('/private.jpg?token=hidden', undefined, [], 'text/html, image/*')
  assert.equal(response.status, 200)
  assert.equal(await response.text(), 'image fixture')
  assert.equal(hits, 2)
  const status = (await (await f.status()).json()) as {
    lastSuccessfulCrawl: { elapsedMs: number; waitingMs: number; headersMs: number }
  }
  assert.partialDeepStrictEqual(status, {
    workerVersion: getCliVersion(),
    browserStarts: 1,
    recovery: { reselections: 0 },
    lastSuccessfulCrawl: {
      upstreamStatus: 200,
      failedAttempts: [{ upstreamStatus: 522, retryAfterMs: 1000 }],
    },
  })
  assert.ok(status.lastSuccessfulCrawl.headersMs >= 90)
  assert.ok(status.lastSuccessfulCrawl.waitingMs >= 990)
  assert.ok(status.lastSuccessfulCrawl.elapsedMs >= 1090)
  assert.doesNotMatch(JSON.stringify(status.lastSuccessfulCrawl), /private|hidden|image fixture|rotation.example|cfRay/)
  assert.equal((await f.request('/missing', undefined, [])).status, 502)
  assert.partialDeepStrictEqual(await (await f.status()).json(), { lastSuccessfulCrawl: status.lastSuccessfulCrawl })
  assert.equal((await f.request('/another.jpg', undefined, [])).status, 200)
  const after = (await (await f.status()).json()) as { lastSuccessfulCrawl: { failedAttempts: unknown[] } }
  assert.deepEqual(after.lastSuccessfulCrawl.failedAttempts, [])
})

await test('header timing belongs to the committed document after a later HTTP 204', async (t) => {
  const paths: string[] = []
  const f = await fixture(
    t,
    (req, res) => {
      paths.push(req.url!)
      if (req.url === '/empty') {
        res.writeHead(204).end()
        return
      }
      setTimeout(() => {
        res.writeHead(200, { 'Content-Type': 'text/html' })
        res.end('<main>Original</main><script>setTimeout(() => location.replace("/empty"), 50)</script>')
      }, 250)
    },
    {},
    1500,
  )
  const response = await f.request('/original', undefined, [])
  assert.partialDeepStrictEqual(await response.json(), { status: 200, finalUrl: origin + '/original' })
  assert.deepEqual(paths, ['/original', '/empty'])
  const { lastSuccessfulCrawl } = (await (await f.status()).json()) as {
    lastSuccessfulCrawl: { headersMs: number }
  }
  assert.ok(lastSuccessfulCrawl.headersMs >= 240, JSON.stringify(lastSuccessfulCrawl))
})

await test('an unconfigured transient response with a stalled body can still retry', async (t) => {
  let requests = 0
  const f = await fixture(
    t,
    (_req, res) => {
      if (++requests === 1) res.writeHead(503, { 'Content-Type': 'text/html' }).flushHeaders()
      else res.writeHead(200, { 'Content-Type': 'text/html' }).end('<main>Ready</main>')
    },
    { navigationTimeoutMs: 1000, maxNavigationAttempts: 2 },
  )
  await waitForFixtureBrowser(f.worker)
  const response = await f.request('/transient', undefined, [])
  const body = (await response.json()) as { content: string; status: number }
  assert.equal(response.status, 200, JSON.stringify(body))
  assert.equal(body.status, 200)
  assert.equal(requests, 2)
  assert.match(body.content, /<main>Ready<\/main>/)
})

await test('Retry-After on a stalled error document survives the navigation timeout', { timeout: 10000 }, async (t) => {
  let requests = 0
  const f = await fixture(
    t,
    (_req, res) => {
      requests++
      res.writeHead(503, { 'Content-Type': 'text/html', 'Retry-After': '60' }).write('<title>')
    },
    { crawlDeadlineMs: 2800, navigationTimeoutMs: 1000 },
  )
  await waitForFixtureBrowser(f.worker)
  const response = await f.request('/stalled', undefined, [])
  // The known HTTP status is authoritative. The server delay exceeds the remaining job budget.
  assert.equal(response.status, 502)
  assert.partialDeepStrictEqual(await response.json(), {
    error: { code: 'UPSTREAM_HTTP_ERROR', upstreamStatus: 503, retryAfterMs: 60000 },
  })
  const status = (await (await f.status()).json()) as { sites: Record<string, { retryAt: number }> }
  assert.ok(status.sites[origin].retryAt > Date.now() + 50000)
  assert.equal(requests, 1)
})
