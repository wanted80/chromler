// Local image fixtures only; run in Docker with --network none.
import assert from 'node:assert/strict'
import { createServer, type RequestListener } from 'node:http'
import { gzipSync } from 'node:zlib'
import { test } from 'node:test'
import { execFile } from 'node:child_process'
import { promisify } from 'node:util'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { setTimeout as delay } from 'node:timers/promises'

import { createChromlerSession, CrawlContentError, CrawlHttpError } from '../chromler.ts'
import { MAX_DOCUMENT_BYTES } from '../document-transfer.ts'
import { WorkerError } from '../worker-policy.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { createWorker } from '../worker.ts'
import { createWorkerFixtureSession, startFixtureWorker } from './worker-fixture.ts'
import { crawlFailureContext } from '../crawl-failure.ts'

const svg = Buffer.from(
  '<?xml version="1.0" encoding="UTF-8"?>\n<svg xmlns="http://www.w3.org/2000/svg"><title>Fixture é 日本</title><script>fetch("/svg-script")</script><image href="/svg-image"/><rect width="10" height="10"/></svg>',
)
const png = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVQIHWP4z8DwHwAFgAI/ScLbtAAAAABJRU5ErkJggg==',
  'base64',
)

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

await test(
  'direct images keep original bytes, redirects and session cookies while page assets stay blocked',
  { timeout: 30000 },
  async () => {
    const paths: string[] = []
    let imageCookie: string | undefined
    const utf16 = Buffer.concat([
      Buffer.from([255, 254]),
      Buffer.from(
        '<?xml version="1.0" encoding="UTF-16"?><svg xmlns="http://www.w3.org/2000/svg"><title>日本</title></svg>',
        'utf16le',
      ),
    ])
    const site = await fixture((request, response) => {
      paths.push(request.url!)
      if (request.url === '/page') {
        response.writeHead(200, { 'Content-Type': 'text/html', 'Set-Cookie': 'fixture=ready; Path=/' })
        response.end(
          '<html><body><main>Before</main><img src="/embedded.png"><video autoplay src="/embedded.mp4"></video><script>document.querySelector("main").textContent="Rendered"</script></body></html>',
        )
      } else if (request.url === '/redirect') {
        response.writeHead(302, { Location: '/without-extension' }).end()
      } else if (request.url === '/without-extension') {
        imageCookie = request.headers.cookie
        response.writeHead(200, { 'Content-Type': 'image/svg+xml; charset=utf-8' }).end(svg)
      } else if (request.url === '/attachment.png') {
        response
          .writeHead(200, { 'Content-Type': 'image/png', 'Content-Disposition': 'attachment; filename="fixture.png"' })
          .end(png)
      } else if (request.url === '/compressed.svg') {
        response.writeHead(200, { 'Content-Type': 'image/svg+xml', 'Content-Encoding': 'gzip' }).end(gzipSync(svg))
      } else if (request.url === '/chunked.png') {
        response.writeHead(200, { 'Content-Type': 'image/png', 'Transfer-Encoding': 'chunked' })
        response.write(png.subarray(0, 10))
        response.end(png.subarray(10))
      } else if (request.url === '/utf16.svg') {
        response.writeHead(200, { 'Content-Type': 'image/svg+xml; charset=utf-16' }).end(utf16)
      } else if (request.url === '/cached.svg') {
        if (request.headers['if-none-match']) response.writeHead(304, { ETag: '"fixture"' }).end()
        else
          response
            .writeHead(200, { 'Content-Type': 'image/svg+xml', 'Cache-Control': 'no-cache', ETag: '"fixture"' })
            .end(svg)
      } else response.writeHead(204).end()
    })
    const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 0, networkIdleTimeoutMs: 1 })
    try {
      const html = await session.crawl(site.origin + '/page#fragment')
      assert.equal(html.finalUrl, site.origin + '/page#fragment')
      assert.equal(paths.filter((path) => path === '/page').length, 1)
      assert.match(html.content, /<main>Rendered<\/main>/)
      assert.equal(html.encoding, undefined)
      assert.equal(paths.includes('/embedded.png'), false)
      assert.equal(paths.includes('/embedded.mp4'), false)
      for (const [path, bytes, mime] of [
        ['/redirect', svg, 'image/svg+xml'],
        ['/attachment.png', png, 'image/png'],
        ['/compressed.svg', svg, 'image/svg+xml'],
        ['/chunked.png', png, 'image/png'],
        ['/utf16.svg', utf16, 'image/svg+xml'],
        ['/cached.svg', svg, 'image/svg+xml'],
        ['/cached.svg', svg, 'image/svg+xml'],
      ] as const) {
        const result = await session.crawl(site.origin + path)
        assert.equal(result.encoding, 'base64')
        assert.equal(result.contentType, mime)
        assert.deepEqual(Buffer.from(result.content, 'base64'), bytes)
        assert.equal(result.finalUrl, site.origin + (path === '/redirect' ? '/without-extension' : path))
      }
      assert.equal(imageCookie, 'fixture=ready')
      assert.equal(paths.filter((path) => path === '/without-extension').length, 1)
      assert.equal(paths.filter((path) => path === '/attachment.png').length, 1)
      assert.equal(paths.filter((path) => path === '/compressed.svg').length, 1)
      assert.equal(paths.filter((path) => path === '/chunked.png').length, 1)
      assert.equal(paths.includes('/svg-script'), false)
      assert.equal(paths.includes('/svg-image'), false)
      await assert.rejects(
        session.crawl(site.origin + '/without-extension', { expectedSelector: 'main' }),
        (error) => error instanceof CrawlContentError && error.code === 'CONTENT_MISMATCH',
      )
      assert.equal(session.connected(), true)
    } finally {
      await session.close()
      await site.close()
    }
  },
)

await test(
  'image failures retain upstream status and Retry-After and never retry denied downloads',
  { timeout: 30000 },
  async () => {
    const paths: string[] = []
    const site = await fixture((request, response) => {
      paths.push(request.url!)
      if (request.url === '/challenge.svg' || request.url === '/html-challenge.svg') {
        response
          .writeHead(200, 'Image Ready', {
            'Content-Type': request.url === '/html-challenge.svg' ? 'text/html' : 'image/svg+xml',
            'Retry-After': '120',
          })
          .end('<html><title>Just a moment...</title><form id="challenge-form"></form></html>')
      } else if (request.url === '/header.svg') {
        response
          .writeHead(200, { 'Content-Type': 'image/svg+xml', 'cf-mitigated': 'challenge', 'Retry-After': '120' })
          .end(svg)
      } else if (/^\/\d{3}$/.test(request.url ?? ''))
        response
          .writeHead(Number(request.url!.slice(1)), {
            'Content-Type': 'image/png',
            'Content-Disposition': 'attachment',
            'Retry-After': '120',
          })
          .end(png)
      else response.writeHead(204).end()
    })
    const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 3, networkIdleTimeoutMs: 1 })
    try {
      for (const status of [300, 401, 403, 406, 429, 503]) {
        await assert.rejects(
          session.crawl(site.origin + '/' + status),
          (error) => error instanceof CrawlHttpError && error.status === status && error.retryAfterMs === 120000,
        )
        assert.equal(paths.filter((path) => path === '/' + status).length, 1)
      }
      for (const path of ['/challenge.svg', '/html-challenge.svg', '/header.svg']) {
        await assert.rejects(session.crawl(site.origin + path), (error) => {
          assert.ok(error instanceof CrawlContentError)
          assert.equal(error.code, 'SITE_CHALLENGE')
          assert.equal(error.retryAfterMs, 120000)
          assert.equal(crawlFailureContext(error).upstreamStatus, 200)
          assert.equal(crawlFailureContext(error).upstreamStatusText, path === '/header.svg' ? 'OK' : 'Image Ready')
          return true
        })
        assert.equal(paths.filter((entry) => entry === path).length, 1)
      }
    } finally {
      await session.close()
      await site.close()
    }
  },
)

await test(
  'image sizes, interrupted bodies and deadlines are bounded without closing the reusable browser',
  { timeout: 30000 },
  async () => {
    let cancelled = false
    const paths: string[] = []
    const site = await fixture((request, response) => {
      paths.push(request.url!)
      if (request.url === '/large-header')
        response
          .writeHead(200, { 'Content-Type': 'image/png', 'Content-Length': MAX_DOCUMENT_BYTES + 1 })
          .flushHeaders()
      else if (request.url === '/large-body')
        response.writeHead(200, { 'Content-Type': 'image/png' }).end(Buffer.alloc(MAX_DOCUMENT_BYTES + 1, 0x42))
      else if (request.url === '/empty') response.writeHead(200, { 'Content-Type': 'image/png' }).end()
      else if (request.url === '/partial') {
        response.writeHead(200, { 'Content-Type': 'image/png', 'Content-Length': png.length + 100 }).write(png)
        setTimeout(() => response.destroy(), 20)
      } else if (request.url === '/slow') {
        response.writeHead(200, { 'Content-Type': 'image/png' }).write(png)
        response.on('close', () => {
          cancelled = true
        })
      } else response.writeHead(200, { 'Content-Type': 'image/png' }).end(png)
    })
    const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 3, networkIdleTimeoutMs: 1 })
    try {
      for (const path of ['/large-header', '/large-body']) {
        await assert.rejects(
          session.crawl(site.origin + path),
          (error) => error instanceof CrawlContentError && error.code === 'CONTENT_TOO_LARGE',
        )
        assert.equal(paths.filter((entry) => entry === path).length, 1)
      }
      await assert.rejects(
        session.crawl(site.origin + '/empty'),
        (error) => error instanceof CrawlContentError && error.code === 'CONTENT_MISMATCH',
      )
      await assert.rejects(session.crawl(site.origin + '/partial'))
      const started = Date.now()
      await assert.rejects(session.crawl(site.origin + '/slow', { pageLoadTimeoutMs: 200 }))
      assert.ok(Date.now() - started < 3000)
      assert.equal(paths.filter((entry) => entry === '/slow').length, 1)
      await delay(20)
      assert.equal(cancelled, true)
      const image = await session.crawl(site.origin + '/recovery')
      assert.deepEqual(Buffer.from(image.content, 'base64'), png)
      assert.equal(session.connected(), true)
    } finally {
      await session.close()
      await site.close()
    }
  },
)

await test('image cooldowns block later HTML/image jobs and survive worker restart', { timeout: 30000 }, async () => {
  const directory = await mkdtemp(join(tmpdir(), 'image-cooldown-'))
  let targetRequests = 0
  const site = await fixture((_request, response) => {
    targetRequests++
    response.writeHead(403, { 'Content-Type': 'image/svg+xml', 'Retry-After': '120' }).end(svg)
  })
  const start = async () => {
    const worker = await createWorker({
      checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
      statePath: join(directory, 'sites.json'),
      minIntervalMs: 0,
      crawlDeadlineMs: 2000,
      createSession: () => createWorkerFixtureSession(new Map([['https://images.example', site.origin]])),
    })
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    return {
      worker,
      request: (path: string) =>
        fetch(`http://127.0.0.1:${address.port}/crawl`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ url: 'https://images.example' + path, allowedOrigins: ['https://images.example'] }),
        }),
    }
  }
  let current = await start()
  try {
    const denied = await current.request('/image.svg')
    assert.equal(denied.status, 502)
    const body = (await denied.json()) as { error: { code: string; upstreamStatus: number; retryAfterMs: number } }
    assert.equal(body.error.code, 'SITE_BLOCKED')
    assert.equal(body.error.upstreamStatus, 403)
    assert.equal(body.error.retryAfterMs, 120000)
    for (const path of ['/page', '/image.svg']) assert.equal((await current.request(path)).status, 504)
    await current.worker.close()
    current = await start()
    const cooldown = await current.request('/page')
    assert.equal(cooldown.status, 504)
    const error = ((await cooldown.json()) as { error: { code: string; retryAfterMs: number } }).error
    assert.equal(error.code, 'CRAWL_DEADLINE_EXCEEDED')
    assert.ok(error.retryAfterMs > 100000)
    assert.equal(targetRequests, 1)
  } finally {
    await current.worker.close()
    await site.close()
    await rm(directory, { recursive: true, force: true })
  }
})

await test('CLI emits image bytes without base64 text or an added newline', { timeout: 30000 }, async (t) => {
  const site = await fixture((_request, response) => response.writeHead(200, { 'Content-Type': 'image/png' }).end(png))
  try {
    const worker = await startFixtureWorker(site.origin)
    t.after(worker.close)
    const result = await promisify(execFile)(
      process.execPath,
      [fileURLToPath(new URL('../chromler.js', import.meta.url)), worker.origin],
      { encoding: 'buffer', timeout: 10000, env: { ...process.env, CHROMLER_API_PORT: worker.port } },
    )
    assert.deepEqual(result.stdout, png)
    assert.equal(result.stderr.length, 0)
  } finally {
    await site.close()
  }
})

await test(
  'image jobs verify the VPN before access, restrict redirects and retain both origin cooldowns',
  { timeout: 30000 },
  async () => {
    let sourceRequests = 0
    let destinationRequests = 0
    let unavailable: string | undefined
    const destination = await fixture((_request, response) => {
      destinationRequests++
      response.writeHead(429, { 'Content-Type': 'image/svg+xml', 'Retry-After': '120' }).end(svg)
    })
    const source = await fixture((_request, response) => {
      sourceRequests++
      response.writeHead(302, { Location: destination.origin + '/image.svg' }).end()
    })
    const worker = await createWorker({
      checkVpn: async () => {
        if (unavailable) throw new WorkerError(unavailable, 'Fixture VPN readiness failure')
        return { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
      },
      minIntervalMs: 0,
      crawlDeadlineMs: 2000,
      createSession: () =>
        createWorkerFixtureSession(
          new Map([
            ['https://images.example', source.origin],
            ['https://cdn.example', destination.origin],
          ]),
        ),
    })
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const request = (url: string, allowedOrigins: string[]) =>
      fetch(`http://127.0.0.1:${address.port}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url, allowedOrigins }),
      })
    try {
      unavailable = 'VPN_UNAVAILABLE'
      const response = await request('https://images.example/image.svg', ['https://images.example'])
      assert.equal(response.status, 503)
      assert.equal(((await response.json()) as { error: { code: string } }).error.code, 'VPN_UNAVAILABLE')
      assert.equal(sourceRequests, 0)
      assert.equal(destinationRequests, 0)
      unavailable = undefined
      const blocked = await request('https://images.example/image.svg', ['https://images.example'])
      assert.notEqual(blocked.status, 200)
      assert.equal(sourceRequests, 1)
      assert.equal(destinationRequests, 0)
      const allowed = ['https://images.example', 'https://cdn.example']
      const denied = await request('https://images.example/image.svg', allowed)
      assert.equal(denied.status, 502)
      const error = ((await denied.json()) as { error: { code: string; upstreamStatus: number } }).error
      assert.equal(error.code, 'SITE_RATE_LIMITED')
      assert.equal(error.upstreamStatus, 429)
      assert.equal(destinationRequests, 1)
      for (const origin of allowed) {
        const cooling = await request(origin + '/image.svg', allowed)
        assert.equal(cooling.status, 504)
        const failure = ((await cooling.json()) as { error: { code: string; retryAfterMs: number } }).error
        assert.equal(failure.code, 'CRAWL_DEADLINE_EXCEEDED')
        assert.ok(failure.retryAfterMs > 100000)
      }
      assert.equal(sourceRequests, 2)
      assert.equal(destinationRequests, 1)
    } finally {
      await worker.close()
      await source.close()
      await destination.close()
    }
  },
)

await test(
  'POST /crawl serves image bytes or explicit base64 JSON and retains the HTML response contract',
  { timeout: 30000 },
  async () => {
    const site = await fixture((request, response) => {
      if (request.url === '/test.svg') response.writeHead(200, { 'Content-Type': 'image/svg+xml' }).end(svg)
      else if (request.url === '/test.png') response.writeHead(200, { 'Content-Type': 'image/png' }).end(png)
      else response.writeHead(200, { 'Content-Type': 'text/html' }).end('<main>HTML fixture</main>')
    })
    const worker = await createWorker({
      checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
      minIntervalMs: 0,
      createSession: () =>
        createWorkerFixtureSession(new Map([['https://images.example', site.origin]]), { networkIdleTimeoutMs: 1 }),
    })
    await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const address = worker.server.address()
    assert.ok(address && typeof address !== 'string')
    const request = (path: string, json = false) =>
      fetch(`http://127.0.0.1:${address.port}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Accept: json ? 'application/json' : '*/*' },
        body: JSON.stringify({ url: 'https://images.example' + path, allowedOrigins: ['https://images.example'] }),
      })
    try {
      for (const [path, bytes, mime] of [
        ['/test.svg', svg, 'image/svg+xml'],
        ['/test.png', png, 'image/png'],
      ] as const) {
        const raw = await request(path)
        assert.equal(raw.status, 200)
        assert.equal(raw.headers.get('content-type'), mime)
        assert.equal(raw.headers.get('content-disposition'), 'attachment')
        assert.equal(raw.headers.get('x-content-type-options'), 'nosniff')
        assert.match(raw.headers.get('content-security-policy')!, /sandbox/)
        assert.deepEqual(Buffer.from(await raw.arrayBuffer()), bytes)
        const json = await request(path, true)
        const body = (await json.json()) as {
          content: string
          encoding: string
          contentType: string
          finalUrl: string
          status: number
        }
        assert.equal(body.encoding, 'base64')
        assert.equal(body.contentType, mime)
        assert.equal(body.status, 200)
        assert.equal(body.finalUrl, 'https://images.example' + path)
        assert.deepEqual(Buffer.from(body.content, 'base64'), bytes)
      }
      const html = await request('/page')
      assert.equal(html.headers.get('content-type'), 'text/html; charset=utf-8')
      assert.match(await html.text(), /<main>HTML fixture<\/main>/)
      const json = (await (await request('/page', true)).json()) as Record<string, unknown>
      assert.deepEqual(Object.keys(json).toSorted(), ['content', 'elapsedMs', 'finalUrl', 'status'])
    } finally {
      await worker.close()
      await site.close()
    }
  },
)
