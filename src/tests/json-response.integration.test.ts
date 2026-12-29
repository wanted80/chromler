// Chromium and worker exercise loopback fixtures only, in Docker with --network none.
import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createServer, type RequestListener } from 'node:http'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'
import { promisify } from 'node:util'
import { brotliCompressSync, deflateSync, gzipSync, zstdCompressSync } from 'node:zlib'
import { MAX_DOCUMENT_BYTES } from '../document-transfer.ts'
import { startFixtureWorker } from './worker-fixture.ts'

async function fixture(t: TestContext, handler: RequestListener) {
  const paths: string[] = []
  const site = createServer((request, response) => {
    if (request.url === '/favicon.ico') return response.writeHead(204).end()
    paths.push(request.url!)
    return handler(request, response)
  })
  await new Promise<void>((resolve) => site.listen(0, '127.0.0.1', resolve))
  const address = site.address()
  assert.ok(address && typeof address !== 'string')
  t.after(() => {
    site.closeAllConnections()
    site.close()
  })
  const worker = await startFixtureWorker('http://127.0.0.1:' + address.port, { challengeCooldownMs: 100 })
  t.after(worker.close)
  const { port, origin } = worker
  const request = (path: string, extra: Record<string, unknown> = {}, envelope = false) =>
    fetch('http://127.0.0.1:' + port + '/crawl', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Accept: envelope ? 'application/json' : '*/*' },
      body: JSON.stringify({ url: origin + path, allowedOrigins: [origin], responseType: 'json', ...extra }),
    })
  return { paths, request, port, origin }
}

await test('JSON capture preserves the original UTF-8 text across redirects, compression, envelopes and the CLI', async (t) => {
  const text = ' { "id": 9007199254740993, "name": "é 日本", "escaped": "\\u003c", "value": 1.00 }\n'
  const { request, paths, port, origin } = await fixture(t, (req, res) => {
    if (req.url === '/redirect') return res.writeHead(302, { Location: '/gzip#record' }).end()
    if (req.url === '/gzip')
      return res
        .writeHead(200, { 'Content-Type': 'application/vnd.example+json', 'Content-Encoding': 'gzip' })
        .end(gzipSync(text))
    if (req.url === '/chunked') {
      res.writeHead(200, { 'Content-Type': 'text/plain' })
      res.write('nu')
      return res.end('ll')
    }
    if (req.url === '/cooldown') res.setHeader('Retry-After', '60')
    return res
      .writeHead(200, { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(text) })
      .end(text)
  })
  const plain = await request('/fixed')
  assert.equal(plain.status, 200)
  assert.equal(plain.headers.get('content-type'), 'application/json')
  assert.equal(plain.headers.get('x-content-type-options'), 'nosniff')
  assert.equal(await plain.text(), text)
  const fixed = await request('/fixed#row%202', {}, true)
  assert.partialDeepStrictEqual(await fixed.json(), { content: text, finalUrl: origin + '/fixed#row%202' })
  const wrapped = await request('/redirect', {}, true)
  const { elapsedMs, ...body } = (await wrapped.json()) as Record<string, unknown>
  assert.equal(typeof elapsedMs, 'number')
  assert.deepEqual(body, { content: text, finalUrl: origin + '/gzip#record', status: 200 })
  assert.equal(await (await request('/chunked')).text(), 'null')
  const { stdout } = await promisify(execFile)(
    process.execPath,
    [fileURLToPath(new URL('../chromler.js', import.meta.url)), origin + '/cli', '--response-type=json'],
    { env: { ...process.env, CHROMLER_API_PORT: port } },
  )
  assert.equal(stdout, text)
  const original = await request('/gzip', { responseType: undefined })
  assert.match(original.headers.get('content-type')!, /^text\/html/)
  assert.match(await original.text(), /<pre\b/)
  const start = Date.now()
  assert.equal(await (await request('/cooldown')).text(), text)
  const status = (await (await fetch('http://127.0.0.1:' + port + '/status')).json()) as {
    sites: Record<string, { retryAt: number }>
  }
  assert.ok(status.sites[origin].retryAt >= start + 60000)
  assert.deepEqual(paths, ['/fixed', '/fixed', '/redirect', '/gzip', '/chunked', '/cli', '/gzip', '/cooldown'])
})

await test('JSON mode checks compressed streams even when the HTTP transfer and a JSON prefix look complete', async (t) => {
  const text = '1234567890123456789'
  const gzip = gzipSync(text)
  const corrupt = Buffer.from(gzip)
  corrupt[corrupt.length - 8] ^= 1 // Invalid gzip CRC with an intact JSON value.
  const responses = new Map<string, [string, Buffer]>([
    ['/fixed', ['gzip', gzip]],
    ['/truncated', ['gzip', gzip.subarray(0, -13)]],
    ['/chunked', ['gzip', gzip.subarray(0, -13)]],
    ['/missing-trailer', ['gzip', gzip.subarray(0, -8)]],
    ['/corrupt', ['gzip', corrupt]],
    ['/gzip-members', ['gzip', Buffer.concat([gzipSync(text.slice(0, 5)), gzipSync(text.slice(5))])]],
    ['/gzip-trailing', ['gzip', Buffer.concat([gzip, Buffer.from('\0junk')])]],
    ['/deflate-trailing', ['deflate', Buffer.concat([deflateSync(text), Buffer.from('junk')])]],
    ['/br-trailing', ['br', Buffer.concat([brotliCompressSync(text), Buffer.from('junk')])]],
    ['/zstd-trailing', ['zstd', Buffer.concat([zstdCompressSync(text), Buffer.from('junk')])]],
    ['/deflate', ['deflate', deflateSync(text)]],
    ['/br', ['br', brotliCompressSync(text)]],
    ['/zstd', ['zstd', zstdCompressSync(text)]],
  ])
  const { request, paths } = await fixture(t, (req, res) => {
    const [encoding, bytes] = responses.get(req.url!)!
    res.setHeader('Content-Type', 'application/json')
    res.setHeader('Content-Encoding', encoding)
    if (req.url === '/chunked') res.setHeader('Transfer-Encoding', 'chunked')
    else res.setHeader('Content-Length', bytes.length)
    res.end(bytes)
  })
  for (const path of responses.keys()) {
    const response = await request(path)
    if (['/fixed', '/gzip-members', '/deflate', '/br', '/zstd'].includes(path)) {
      assert.equal(response.status, 200, path)
      assert.equal(await response.text(), text, path)
    } else {
      assert.equal(response.status, 422, path)
      assert.partialDeepStrictEqual(await response.json(), { error: { code: 'CONTENT_MISMATCH' } }, path)
    }
  }
  assert.deepEqual(paths, [...responses.keys()])
})

await test('JSON mode keeps the HTTP retry policy for JSON strings containing challenge markup', async (t) => {
  const markup = '<h1>Just a moment...</h1>'
  let attempts = 0
  const { request, paths } = await fixture(t, (req, res) => {
    res.setHeader('Content-Type', 'application/json')
    if (req.url === '/challenge') return res.writeHead(503, { 'Content-Encoding': 'gzip' }).end(gzipSync(markup))
    if (++attempts === 1) return res.writeHead(503).end(JSON.stringify({ pageTemplate: markup }))
    return res.end('{"ok":true}')
  })
  const response = await request('/retry')
  assert.equal(response.status, 200)
  assert.deepEqual(await response.json(), { ok: true })
  const challenge = await request('/challenge')
  assert.equal(challenge.status, 422)
  assert.partialDeepStrictEqual(await challenge.json(), { error: { code: 'SITE_CHALLENGE' } })
  assert.deepEqual(paths, ['/retry', '/retry', '/challenge'])
})

await test('a configured 522 remains a denial and does not inherit the redirect Ray ID', async (t) => {
  const { request, paths } = await fixture(t, (req, res) => {
    if (req.url === '/start')
      return res.writeHead(302, { Location: '/unavailable', 'cf-ray': '0123456789abcdef-AMS' }).end()
    return res.writeHead(522, { 'Content-Type': 'application/json' }).end('{"error":"unavailable"}')
  })
  const response = await request('/start', { extraBlockStatuses: [522] })
  assert.equal(response.status, 502)
  const body = await response.text()
  assert.partialDeepStrictEqual(JSON.parse(body), { error: { code: 'SITE_BLOCKED', upstreamStatus: 522 } })
  assert.doesNotMatch(body, /cfRay|0123456789abcdef/)
  assert.deepEqual(paths, ['/start', '/unavailable'])
})

await test('JSON mode rejects partial numbers and preserves the server cooldown', async (t) => {
  const { request, paths, port, origin } = await fixture(t, (_req, res) => {
    res.writeHead(206, { 'Content-Range': 'bytes 0-2/5', 'Content-Length': 3, 'Retry-After': '60' }).end('123')
  })
  const start = Date.now()
  const response = await request('/partial')
  assert.equal(response.status, 422)
  assert.equal(response.headers.get('retry-after'), '60')
  assert.partialDeepStrictEqual(await response.json(), { error: { code: 'CONTENT_MISMATCH' } })
  const status = (await (await fetch('http://127.0.0.1:' + port + '/status')).json()) as {
    sites: Record<string, { retryAt: number }>
  }
  assert.ok(status.sites[origin].retryAt >= start + 60000)
  assert.deepEqual(paths, ['/partial'])
})

await test('JSON mode rejects invalid options before navigation and never returns error content as a successful download', async (t) => {
  const { request, paths } = await fixture(t, (req, res) => {
    switch (req.url) {
      case '/html':
        return res.writeHead(200, { 'Content-Type': 'text/html' }).end('<script>fetch("/executed")</script>')
      case '/bad-utf8':
        return res.end(Buffer.from([34, 255, 34]))
      case '/empty':
        return res.writeHead(204).end()
      case '/truncated':
        // A syntactically valid prefix must still fail when the original transfer breaks.
        res.writeHead(200, { 'Content-Type': 'application/json', 'Content-Length': 12 }).write('{}')
        return setTimeout(() => res.destroy(), 30)
      case '/large':
        return res
          .writeHead(200, { 'Content-Encoding': 'gzip' })
          .end(gzipSync(Buffer.alloc(MAX_DOCUMENT_BYTES + 1, 32)))
      case '/challenge':
        return res.writeHead(200, { 'Content-Type': 'application/json' }).end('<title>Just a moment...</title>')
      case '/denial':
        return res.writeHead(406, { 'Content-Type': 'text/html' }).end('<form id="challenge-form"></form>')
      case '/blocked':
        return res.writeHead(406).end('{"error":"denied"}')
      case '/limited':
        return res.writeHead(429, { 'Retry-After': '120', 'Content-Encoding': 'gzip' }).end(gzipSync('{}'))
      default:
        return res.writeHead(200, { 'Content-Type': 'application/json' }).end('{"fixture-private":')
    }
  })
  for (const extra of [{ responseType: 'auto' }, { responseType: null }, { expectedSelector: 'main' }]) {
    const response = await request('/invalid', extra)
    assert.equal(response.status, 400)
    assert.partialDeepStrictEqual(await response.json(), { error: { code: 'INVALID_REQUEST' } })
  }
  assert.deepEqual(paths, [])
  const cases = [
    ['/invalid', 'CONTENT_MISMATCH'],
    ['/html', 'CONTENT_MISMATCH'],
    ['/bad-utf8', 'CONTENT_MISMATCH'],
    ['/empty', 'CONTENT_MISMATCH'],
    ['/truncated', 'CONTENT_MISMATCH'],
    ['/large', 'CONTENT_TOO_LARGE'],
    ['/challenge', 'SITE_CHALLENGE'],
    ['/denial', 'SITE_CHALLENGE'],
    ['/blocked', 'SITE_BLOCKED'],
    ['/limited', 'SITE_RATE_LIMITED'],
  ] as const
  for (const [path, code] of cases) {
    const response = await request(path, { extraBlockStatuses: [406] })
    const body = await response.text()
    assert.doesNotMatch(body, /fixture-private/)
    assert.equal(response.status, path === '/blocked' || path === '/limited' ? 502 : 422, path + ' ' + body)
    assert.partialDeepStrictEqual(JSON.parse(body), { error: { code } }, path)
    if (path === '/limited') assert.equal(response.headers.get('retry-after'), '120')
  }
  assert.deepEqual(
    paths,
    cases.map(([path]) => path),
  )
})
