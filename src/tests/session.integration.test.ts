import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import assert from 'node:assert/strict'
import { createServer, type RequestListener } from 'node:http'
import { test } from 'node:test'
import { Browser } from 'puppeteer'

import { createChromlerSession } from '../chromler.ts'
import { createWorker } from '../worker.ts'
import { createWorkerFixtureSession, crawlFixture as crawl, waitForFixtureBrowser } from './worker-fixture.ts'

async function fixture(handler: RequestListener) {
  const server = createServer(handler)
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  return {
    origin: `http://127.0.0.1:${address.port}`,
    close: async () => {
      server.closeAllConnections()
      await new Promise<void>((resolve) => server.close(() => resolve()))
    },
  }
}

await test('browser activation keeps later navigation timeouts independent', { timeout: 15000 }, async (t) => {
  const json = '{"items":[]}'
  let requests = 0
  const site = await fixture((_request, response) => {
    requests++
    setTimeout(() => response.writeHead(200, { 'Content-Type': 'application/json' }).end(json), 2200)
  })
  t.after(site.close)
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    browser: { launchTimeoutMs: 2000, protocolTimeoutMs: 10000 },
    maxNavigationAttempts: 1,
  })
  t.after(worker.close)
  await waitForFixtureBrowser(worker)
  await worker.activateBrowser(AbortSignal.timeout(5000))
  const result = await worker.submit(
    {
      url: site.origin + '/slow.json',
      allowedOrigins: new Set([site.origin]),
      extraBlockStatuses: new Set(),
      responseType: 'json',
      timeoutMs: 6000,
    },
    new AbortController().signal,
  )
  assert.equal(result.content, json)
  assert.equal(requests, 1)
})

await test('the worker replaces a browser after its page target times out', { timeout: 30000 }, async (t) => {
  let requests = 0
  const site = await fixture((request, response) => {
    if (request.url === '/') requests++
    response.end('<main>Fixture page</main>')
  })
  const browsers = new Set<Browser>()
  let stall = true
  // oxlint-disable-next-line typescript/unbound-method -- The mock calls the original with the current browser receiver.
  const waitForTarget = Browser.prototype.waitForTarget
  t.mock.method(
    Browser.prototype,
    'waitForTarget',
    function (this: Browser, ...args: Parameters<typeof waitForTarget>) {
      if (stall && this.browserContexts().some((context) => context.id)) {
        browsers.add(this)
        return waitForTarget.call(this, () => false, { timeout: 25 })
      }
      return waitForTarget.apply(this, args)
    },
  )
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Austria')! }),
    minIntervalMs: 0,
    schedulerIntervalMs: 5,
    maxNavigationAttempts: 2,
    browser: { retryDelayMs: 1 },
    createSession: () => createWorkerFixtureSession(new Map([['https://site.example', site.origin]])),
  })
  try {
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const request = () =>
      fetch(`http://127.0.0.1:${address.port}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url: 'https://site.example/', allowedOrigins: ['https://site.example'] }),
      })
    const failed = await request()
    assert.equal(failed.status, 502)
    const { error } = (await failed.json()) as {
      error: { failedAttempts: Array<{ phase: string; elapsedMs: number }> } & Record<string, unknown>
    }
    const { failedAttempts, ...details } = error
    assert.deepEqual(details, {
      code: 'CRAWL_FAILED',
      message: 'Timed out after waiting 25ms',
      retryAfterMs: null,
      phase: 'page-creation',
      originalError: { name: 'TimeoutError', message: 'Timed out after waiting 25ms' },
    })
    assert.deepEqual(
      failedAttempts.map(({ phase }) => phase),
      ['page-creation', 'page-creation'],
    )
    assert.ok(failedAttempts.every(({ elapsedMs }) => elapsedMs >= 25))
    assert.equal(browsers.size, 2)
    assert.ok([...browsers].every((browser) => !browser.connected))
    assert.equal(requests, 0)
    stall = false
    const next = await request()
    assert.equal(next.status, 200)
    assert.match(await next.text(), /Fixture page/)
    assert.equal(requests, 1)
  } finally {
    await worker.close()
    await site.close()
  }
})

for (const fingerprintProfileId of ['windows11-nl-1920', 'macos-nl-1440']) {
  await test(
    `${fingerprintProfileId} keeps native geometry and full-version hints consistent with HTTP`,
    { timeout: 30000 },
    async () => {
      const site = await fixture((request, response) => {
        if (request.url === '/headers') {
          response.setHeader('Content-Type', 'application/json')
          response.end(JSON.stringify(request.headers))
          return
        }
        response.setHeader('Accept-CH', 'Sec-CH-UA-Full-Version-List, Sec-CH-UA-Platform-Version, Sec-CH-UA-Arch')
        response.setHeader('Content-Type', 'text/html')
        response.end(`<!doctype html><pre id="identity"></pre><script>
        (async () => {
          const geometry = {
            screenOwn:Object.getOwnPropertyNames(screen),
            screen:[screen.width,screen.height,screen.availWidth,screen.availHeight],
            window:[outerWidth,outerHeight],viewport:[innerWidth,innerHeight],
            outerGetter:Function.prototype.toString.call(Object.getOwnPropertyDescriptor(window,'outerWidth').get)
          };
          const hints = await navigator.userAgentData.getHighEntropyValues(['platformVersion', 'architecture', 'fullVersionList']);
          const headers = await (await fetch('/headers')).json();
          document.getElementById('identity').textContent = JSON.stringify({
            ua:navigator.userAgent, hints, headers, ...geometry
          });
        })();
      </script>`)
      })
      try {
        const result = await crawl(site.origin, { fingerprintProfileId, retries: 0 })
        const raw = result.content.match(/<pre id="identity">([^<]+)<\/pre>/)?.[1]
        assert.ok(raw)
        const actual = JSON.parse(raw.replaceAll('&amp;', '&')) as {
          ua: string
          hints: { platformVersion: string; architecture: string; fullVersionList: Array<{ version: string }> }
          headers: Record<string, string>
          screenOwn: string[]
          screen: number[]
          window: number[]
          viewport: number[]
          outerGetter: string
        }
        const profile = result.browserFingerprintProfile
        assert.equal(actual.ua, actual.headers['user-agent'])
        assert.ok(actual.ua.includes(`Chrome/${result.browserRuntimeInfo.version.split('.')[0]}.0.0.0 `))
        assert.equal(actual.hints.platformVersion, profile.userAgent.platformVersion)
        assert.equal(actual.hints.architecture, profile.userAgent.architecture)
        assert.equal(JSON.parse(actual.headers['sec-ch-ua-platform-version']), profile.userAgent.platformVersion)
        assert.ok(actual.hints.fullVersionList.some(({ version }) => version === result.browserRuntimeInfo.version))
        assert.ok(actual.headers['sec-ch-ua-full-version-list'].includes(result.browserRuntimeInfo.version))
        assert.deepEqual(actual.screenOwn, [])
        assert.match(actual.outerGetter, /\[native code\]/)
        assert.deepEqual(actual.screen, [
          profile.screen.width,
          profile.screen.height,
          profile.screen.availWidth,
          profile.screen.availHeight,
        ])
        assert.deepEqual(actual.window, [profile.window.outerWidth, profile.window.outerHeight])
        assert.deepEqual(actual.viewport, [profile.viewport.width, profile.viewport.height])
      } finally {
        await site.close()
      }
    },
  )
}

await test('native mode keeps the actual Linux GPU and native screen properties', { timeout: 30000 }, async () => {
  const site = await fixture((_request, response) =>
    response.end(`<!doctype html><html><body><pre id="native"></pre><script>
    const gl = document.createElement('canvas').getContext('webgl')
    const ext = gl?.getExtension('WEBGL_debug_renderer_info')
    document.getElementById('native').textContent = JSON.stringify({platform:navigator.platform,
      ua:navigator.userAgent, navigatorOwn:Object.getOwnPropertyNames(navigator),
      screenOwn:Object.getOwnPropertyNames(screen), width:screen.width, innerWidth, outerWidth,
      gpu:ext ? gl.getParameter(ext.UNMASKED_RENDERER_WEBGL) : 'unavailable'})
  </script></body></html>`),
  )
  try {
    const result = await crawl(site.origin, { fingerprintProfileId: 'native', retries: 0 })
    const raw = result.content.match(/<pre id="native">([^<]+)<\/pre>/)?.[1]
    assert.ok(raw)
    const actual = JSON.parse(raw) as {
      platform: string
      ua: string
      navigatorOwn: string[]
      screenOwn: string[]
      width: number
      innerWidth: number
      outerWidth: number
      gpu: string
    }
    assert.equal(actual.platform, result.browserFingerprintProfile.navigator.platform)
    assert.equal(actual.gpu, result.browserFingerprintProfile.webgl.renderer)
    assert.deepEqual(actual.navigatorOwn, [])
    assert.deepEqual(actual.screenOwn, [])
    assert.equal(actual.width, actual.innerWidth)
    assert.equal(actual.outerWidth, actual.innerWidth)
    if (process.platform === 'linux') {
      assert.match(actual.platform, /Linux/)
      assert.doesNotMatch(actual.ua, /Windows|Macintosh|HeadlessChrome/)
      assert.doesNotMatch(actual.gpu, /Direct3D|Metal Renderer/)
    }
  } finally {
    await site.close()
  }
})

await test('a warm browser retains per-origin cookies and isolates another origin', { timeout: 30000 }, async () => {
  const handler: RequestListener = (request, response) => {
    if (request.url === '/set') response.setHeader('Set-Cookie', 'session=fixture; SameSite=Lax; Path=/')
    response.end(`<main>${request.headers.cookie || 'no-cookie'}</main>`)
  }
  const first = await fixture(handler)
  const second = await fixture(handler)
  const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 0 })
  try {
    await session.crawl(`${first.origin}/set`)
    assert.match((await session.crawl(`${first.origin}/read`)).content, /session=fixture/)
    assert.match((await session.crawl(`${second.origin}/read`)).content, /no-cookie/)
    assert.ok(session.connected())
  } finally {
    await session.close()
    await first.close()
    await second.close()
  }
})

await test('a warm worker returns cached HTML after HTTP 304 revalidation', { timeout: 30000 }, async () => {
  let requests = 0
  let revalidations = 0
  const site = await fixture((request, response) => {
    if (request.url !== '/results') {
      response.writeHead(204).end()
      return
    }
    requests += 1
    response.setHeader('ETag', '"results-v1"')
    response.setHeader('Cache-Control', 'no-cache')
    if (request.headers['if-none-match'] === '"results-v1"') {
      revalidations += 1
      response.writeHead(304).end()
      return
    }
    response.setHeader('Content-Type', 'text/html')
    response.end('<!doctype html><main id="results">Cached results</main>')
  })
  const worker = await createWorker({
    checkVpn: async () => ({ ip: 'offline-fixture', country: getBrowserProfileCountry('Netherlands')! }),
    minIntervalMs: 0,
    createSession: () => createWorkerFixtureSession(new Map([['https://fixture.example', site.origin]])),
  })
  try {
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const endpoint = `http://127.0.0.1:${address.port}`
    for (let index = 0; index < 3; index += 1) {
      const response = await fetch(`${endpoint}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          url: 'https://fixture.example/results',
          allowedOrigins: ['https://fixture.example'],
          expectedSelector: '#results',
        }),
      })
      const content = await response.text()
      assert.equal(response.status, 200, content)
      assert.match(content, /<main id="results">Cached results<\/main>/)
    }
    const mismatch = await fetch(`${endpoint}/crawl`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        url: 'https://fixture.example/results',
        allowedOrigins: ['https://fixture.example'],
        expectedSelector: '#missing',
      }),
    })
    assert.equal(mismatch.status, 422)
    assert.equal(((await mismatch.json()) as { error: { code: string } }).error.code, 'CONTENT_MISMATCH')
    assert.equal(requests, 4)
    assert.equal(revalidations, 3)
    const status = (await (await fetch(`${endpoint}/status`)).json()) as { browserStarts: number }
    assert.equal(status.browserStarts, 1)
  } finally {
    await worker.close()
    await site.close()
  }
})

await test(
  'a cancelled navigation closes its page without destroying the warm browser',
  { timeout: 30000 },
  async () => {
    const controller = new AbortController()
    const site = await fixture((request, response) => {
      // Cancel only once navigation reaches the fixture, after page preparation finishes.
      if (request.url === '/wait') controller.abort()
      else response.end('<main>Ready</main>')
    })
    const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 0 })
    try {
      const cancelled = session.crawl(`${site.origin}/wait`, { signal: controller.signal })
      await assert.rejects(session.crawl(site.origin), /only one crawl at a time/)
      await assert.rejects(cancelled, { name: 'AbortError' })
      assert.equal(session.connected(), true)
      assert.match((await session.crawl(site.origin)).content, /Ready/)
    } finally {
      await session.close()
      await site.close()
    }
  },
)

await test('a top-level redirect cannot leave the worker origin allowlist', { timeout: 30000 }, async () => {
  let leaked = 0
  const denied = await fixture((_request, response) => {
    leaked += 1
    response.end('Not allowed')
  })
  const allowed = await fixture((_request, response) => response.writeHead(302, { Location: denied.origin }).end())
  const session = await createChromlerSession({
    retries: 0,
    navigationGuard: (url) => {
      if (new URL(url).origin !== allowed.origin) throw new Error('Not allowed')
    },
  })
  try {
    await assert.rejects(session.crawl(allowed.origin))
    assert.equal(leaked, 0)
  } finally {
    await session.close()
    await allowed.close()
    await denied.close()
  }
})

await test('a reused worker enforces each request list before following a redirect', { timeout: 30000 }, async () => {
  let destinationRequests = 0
  const destination = await fixture((request, response) => {
    if (request.url === '/landing') destinationRequests++
    response.setHeader('Cache-Control', 'no-store')
    response.end('<!doctype html><main id="destination">Destination fixture</main>')
  })
  const source = await fixture((_request, response) => {
    response.writeHead(302, { Location: destination.origin + '/landing', 'Cache-Control': 'no-store' }).end()
  })
  const worker = await createWorker({
    checkVpn: async () => ({ ip: 'offline-fixture', country: getBrowserProfileCountry('Netherlands')! }),
    minIntervalMs: 0,
    createSession: () =>
      createWorkerFixtureSession(
        new Map([
          ['https://source.example', source.origin],
          ['https://destination.example', destination.origin],
        ]),
      ),
  })
  try {
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const endpoint = `http://127.0.0.1:${address.port}`
    const request = (allowedOrigins: string[]) =>
      fetch(endpoint + '/crawl', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
        body: JSON.stringify({ url: 'https://source.example/page', allowedOrigins }),
      })
    const blocked = await request(['https://source.example'])
    assert.equal(blocked.status, 400)
    assert.equal(((await blocked.json()) as { error: { code: string } }).error.code, 'TARGET_NOT_ALLOWED')
    assert.equal(destinationRequests, 0)

    const allowed = await request(['https://source.example', 'https://destination.example'])
    assert.equal(allowed.status, 200)
    const result = (await allowed.json()) as { finalUrl: string; content: string }
    assert.equal(result.finalUrl, 'https://destination.example/landing')
    assert.match(result.content, /Destination fixture/)
    assert.equal(destinationRequests, 1)

    const restrictedAgain = await request(['https://source.example'])
    assert.equal(restrictedAgain.status, 400)
    await restrictedAgain.text()
    assert.equal(destinationRequests, 1)
    const status = (await (await fetch(endpoint + '/status')).json()) as { browserStarts: number }
    assert.equal(status.browserStarts, 1)
  } finally {
    await worker.close()
    await source.close()
    await destination.close()
  }
})

await test(
  'a POST additional status honors Retry-After for the source and actual redirect destination',
  { timeout: 30000 },
  async () => {
    let sourceRequests = 0
    let destinationRequests = 0
    const destination = await fixture((request, response) => {
      if (request.url === '/blocked') destinationRequests++
      response.writeHead(406, { 'Retry-After': '120', 'Cache-Control': 'no-store' }).end('<main>Fixture error</main>')
    })
    const source = await fixture((request, response) => {
      if (request.url === '/start') sourceRequests++
      response.writeHead(302, { Location: destination.origin + '/blocked', 'Cache-Control': 'no-store' }).end()
    })
    const worker = await createWorker({
      checkVpn: async () => ({ ip: 'offline-fixture', country: getBrowserProfileCountry('Netherlands')! }),
      minIntervalMs: 0,
      crawlDeadlineMs: 5000,
      createSession: () =>
        createWorkerFixtureSession(
          new Map([
            ['https://source.example', source.origin],
            ['https://destination.example', destination.origin],
          ]),
        ),
    })
    try {
      await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
      const address = worker.server.address()
      assert.ok(address && typeof address !== 'string')
      const request = (url: string, extraBlockStatuses?: number[]) =>
        fetch(`http://127.0.0.1:${address.port}/crawl`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            url,
            allowedOrigins: ['https://source.example', 'https://destination.example'],
            extraBlockStatuses,
          }),
        })
      const blocked = await request('https://source.example/start', [406])
      assert.equal(blocked.status, 502)
      assert.equal(blocked.headers.get('retry-after'), '120')
      const error = ((await blocked.json()) as { error: { code: string; upstreamStatus: number } }).error
      assert.equal(error.code, 'SITE_BLOCKED')
      assert.equal(error.upstreamStatus, 406)
      for (const url of ['https://source.example/start', 'https://destination.example/blocked']) {
        const cooling = await request(url)
        assert.equal(cooling.status, 504)
        assert.equal(((await cooling.json()) as { error: { code: string } }).error.code, 'CRAWL_DEADLINE_EXCEEDED')
      }
      assert.equal(sourceRequests, 1)
      assert.equal(destinationRequests, 1)
    } finally {
      await worker.close()
      await source.close()
      await destination.close()
    }
  },
)

await test('an additional denial ends its browser crawl without locking later pages', { timeout: 30000 }, async () => {
  let blockedRequests = 0
  let nextRequests = 0
  const site = await fixture((request, response) => {
    response.setHeader('Cache-Control', 'no-store')
    if (request.url === '/blocked') {
      blockedRequests++
      response.writeHead(406).end('<main>Fixture error</main>')
    } else {
      if (request.url === '/next') nextRequests++
      response.end('<main>Next fixture page</main>')
    }
  })
  const worker = await createWorker({
    checkVpn: async () => ({ ip: 'offline-fixture', country: getBrowserProfileCountry('Netherlands')! }),
    minIntervalMs: 0,
    createSession: () => createWorkerFixtureSession(new Map([['https://site.example', site.origin]])),
  })
  try {
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const request = (path: string) =>
      fetch(`http://127.0.0.1:${address.port}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          url: `https://site.example${path}`,
          allowedOrigins: ['https://site.example'],
          extraBlockStatuses: [406],
        }),
      })
    const blocked = await request('/blocked')
    assert.equal(blocked.status, 502)
    const error = ((await blocked.json()) as { error: { code: string; retryAfterMs: number | null } }).error
    assert.equal(error.code, 'SITE_BLOCKED')
    assert.equal(error.retryAfterMs, null)
    const next = await request('/next')
    assert.equal(next.status, 200)
    assert.match(await next.text(), /Next fixture page/)
    assert.equal(blockedRequests, 1)
    assert.equal(nextRequests, 1)
  } finally {
    await worker.close()
    await site.close()
  }
})

for (const profile of ['native', 'windows11-nl-1920']) {
  await test(
    profile + ' service locale overrides ignore CLI environment and keep browser language aligned',
    { timeout: 30000 },
    async () => {
      const savedLocale = process.env.CHROMLER_LOCALE
      const savedTimezone = process.env.CHROMLER_TIMEZONE
      process.env.CHROMLER_LOCALE = 'invalid_locale'
      process.env.CHROMLER_TIMEZONE = 'invalid_timezone'
      const site = await fixture((request, response) => {
        response.setHeader('Content-Type', 'text/html')
        response.end(
          '<!doctype html><pre id="actual"></pre><script>document.getElementById("actual").textContent=JSON.stringify({language:navigator.language,timezone:Intl.DateTimeFormat().resolvedOptions().timeZone})</script>',
        )
      })
      let session: Awaited<ReturnType<typeof createChromlerSession>> | undefined
      try {
        session = await createChromlerSession({
          fingerprintProfileId: profile,
          locale: 'sv-SE',
          timezone: 'Europe/Stockholm',
          runtimeEnvironment: false,
          noSandbox: true,
          executablePath: '/usr/bin/chromium',
          retries: 0,
        })
        const result = await session.crawl(site.origin)
        assert.equal(result.browserFingerprintProfile.locale, 'sv-SE')
        assert.equal(result.browserFingerprintProfile.timezoneId, 'Europe/Stockholm')
        assert.deepEqual(result.browserFingerprintProfile.navigator.languages, ['sv-SE', 'sv'])
        assert.ok(result.content.includes('"language":"sv-SE","timezone":"Europe/Stockholm"'))
      } finally {
        await session?.close()
        await site.close()
        if (savedLocale === undefined) delete process.env.CHROMLER_LOCALE
        else process.env.CHROMLER_LOCALE = savedLocale
        if (savedTimezone === undefined) delete process.env.CHROMLER_TIMEZONE
        else process.env.CHROMLER_TIMEZONE = savedTimezone
      }
    },
  )
}

await test('a later committed main document supplies the final status and body', { timeout: 30000 }, async (t) => {
  const site = await fixture((req, res) => {
    res.setHeader('Content-Type', 'text/html')
    if (req.url === '/gone') res.writeHead(404).end('<main>Gone</main>')
    else if (req.url === '/created') res.writeHead(201).end('<main>Created</main>')
    else
      res.end(
        '<main>Loading</main><script>setTimeout(() => location.replace("' +
          (req.url === '/success' ? '/created' : '/gone') +
          '"), 75)</script>',
      )
  })
  t.after(site.close)
  await assert.rejects(crawl(site.origin + '/failure', { retries: 0 }), { name: 'CrawlHttpError', status: 404 })
  const created = await crawl(site.origin + '/success')
  assert.equal(created.status, 201)
  assert.equal(created.finalUrl, site.origin + '/created')
  assert.match(created.content, /<main>Created<\/main>/)
})
