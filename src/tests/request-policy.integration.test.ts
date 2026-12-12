import assert from 'node:assert/strict'
import { mkdtemp, rm } from 'node:fs/promises'
import { createServer, type RequestListener } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { createWorker } from '../worker.ts'
import { createWorkerFixtureSession, waitForFixtureBrowser } from './worker-fixture.ts'

async function site(t: TestContext, handler: RequestListener) {
  const server = createServer((request, response) => {
    response.setHeader('Cache-Control', 'no-store')
    if (request.url === '/fixture-permissions') response.end('<!doctype html>')
    else handler(request, response)
  })
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  t.after(async () => {
    server.closeAllConnections()
    await new Promise<void>((resolve) => server.close(() => resolve()))
  })
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  return `http://127.0.0.1:${address.port}`
}

async function workerFixture(
  t: TestContext,
  origins: ReadonlyMap<string, string>,
  statePath: string,
  minIntervalMs = 0,
  loopbackSource?: string,
) {
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    statePath,
    minIntervalMs,
    crawlDeadlineMs: 5000,
    createSession: async () => {
      const session = await createWorkerFixtureSession(origins)
      if (loopbackSource) {
        // Replayed documents lack a network peer address. Chromium requires this origin's
        // loopback permission to reach the other fixture ports in the network-isolated container.
        try {
          await session.crawl(loopbackSource + '/fixture-permissions', {
            onPageReady: async (page) => {
              const url = new URL(page.url())
              assert.equal(url.hostname, '127.0.0.1')
              await page
                .browserContext()
                .setPermission(url.origin, { permission: { name: 'loopback-network' }, state: 'granted' })
            },
          })
        } catch (error) {
          await session.close()
          throw error
        }
      }
      return session
    },
  })
  t.after(() => worker.close())
  await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
  const address = worker.server.address()
  assert.ok(address && typeof address !== 'string')
  const endpoint = `http://127.0.0.1:${address.port}`
  const request = (url: string, allowedOrigins = [...origins.keys()], signal?: AbortSignal) =>
    fetch(endpoint + '/crawl', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      body: JSON.stringify({ url, allowedOrigins }),
      signal,
    })
  return { worker, request, status: () => fetch(endpoint + '/status') }
}

async function stateFile(t: TestContext) {
  const directory = await mkdtemp(join(tmpdir(), 'request-policy-'))
  t.after(() => rm(directory, { recursive: true, force: true }))
  return join(directory, 'sites.json')
}

await test('a refused redirect preserves Retry-After on its source across restart', { timeout: 20000 }, async (t) => {
  let arrivals = 0
  const destination = await site(t, (_req, res) => {
    arrivals++
    res.end()
  })
  const source = await site(t, (_req, res) => {
    res.writeHead(302, { Location: destination + '/refused', 'Retry-After': '60' }).end()
  })
  const origin = 'https://source.test'
  const other = 'https://destination.test'
  const origins = new Map([
    [origin, source],
    [other, destination],
  ])
  const path = await stateFile(t)
  const first = await workerFixture(t, origins, path)
  const refused = await first.request(origin, [origin])
  assert.partialDeepStrictEqual(await refused.json(), { error: { code: 'TARGET_NOT_ALLOWED' } })
  await first.worker.close()
  const restarted = await workerFixture(t, origins, path)
  const status = (await (await restarted.status()).json()) as { sites: Record<string, { retryAt: number }> }
  assert.ok(status.sites[origin].retryAt > Date.now() + 50000)
  assert.equal(status.sites[other], undefined)
  assert.equal(arrivals, 0)
})

for (const resource of [false, true]) {
  for (const wait of [undefined, '5', '120']) {
    await test(`429 challenge on ${resource ? 'resource' : 'document'} retains the rate limit with Retry-After ${wait ?? 'absent'}`, async (t) => {
      let requests = 0
      let after = 0
      const local = await site(t, (req, res) => {
        if (req.url === '/after') after++
        if (req.url === '/page') {
          res.setHeader('Content-Type', 'text/html')
          res.end('<main>OK</main><script>fetch("/limited").catch(()=>{}).finally(()=>fetch("/after"))</script>')
        } else if (req.url === '/limited') {
          requests++
          if (wait) res.setHeader('Retry-After', wait)
          res.writeHead(429, { 'cf-mitigated': 'challenge' }).end()
        } else res.writeHead(204).end()
      })
      const origin = 'https://limited.test'
      const origins = new Map([[origin, local]])
      const path = await stateFile(t)
      const first = await workerFixture(t, origins, path)
      await waitForFixtureBrowser(first.worker)
      const start = Date.now()
      const response = await first.request(origin + (resource ? '/page' : '/limited'))
      const expected = Math.max(60, Number(wait ?? 0))
      assert.equal(response.status, resource ? 200 : 422)
      if (!resource) {
        assert.equal(response.headers.get('retry-after'), String(expected))
        assert.partialDeepStrictEqual(await response.json(), {
          error: { code: 'SITE_CHALLENGE', upstreamStatus: 429, retryAfterMs: expected * 1000 },
        })
      }
      assert.equal(requests, 1)
      assert.equal(after, 0)
      await first.worker.close()
      const restarted = await workerFixture(t, origins, path)
      const status = (await (await restarted.status()).json()) as { sites: Record<string, { retryAt: number }> }
      assert.ok(status.sites[origin].retryAt >= start + expected * 1000)
    })
  }
}

for (const kind of ['html', 'image', 'resource']) {
  await test(`successful ${kind} retains Retry-After across restart`, async (t) => {
    let followups = 0
    const local = await site(t, (req, res) => {
      if (req.url === '/after') followups++
      if (kind === 'resource' && req.url === '/page') {
        res.setHeader('Content-Type', 'text/html')
        res.end(
          '<main>OK</main><script>fetch("/data").then(r=>r.text()).then(s=>{document.querySelector("main").textContent=s;fetch("/after")})</script>',
        )
        return
      }
      res.setHeader('Retry-After', '60')
      if (kind === 'image') res.writeHead(200, { 'Content-Type': 'image/png' }).end('fixture')
      else
        res.writeHead(200, { 'Content-Type': 'text/html' }).end(kind === 'resource' ? 'loaded' : '<main>loaded</main>')
    })
    const origin = 'https://successful.test'
    const origins = new Map([[origin, local]])
    const path = await stateFile(t)
    const first = await workerFixture(t, origins, path)
    const start = Date.now()
    const response = await first.request(origin + '/page')
    assert.equal(response.status, 200)
    const result = (await response.json()) as { content: string }
    if (kind === 'image') assert.equal(result.content, Buffer.from('fixture').toString('base64'))
    else assert.match(result.content, /<main>loaded<\/main>/)
    assert.equal(followups, 0)
    await first.worker.close()
    const restarted = await workerFixture(t, origins, path)
    const status = (await (await restarted.status()).json()) as { sites: Record<string, { retryAt: number }> }
    assert.ok(status.sites[origin].retryAt >= start + 60000)
  })
}

for (const status of [403, 429, 200, 503]) {
  await test(
    `page API ${status} preserves main content and saves its resource cooldown across worker restarts`,
    { timeout: 30000 },
    async (t) => {
      let apiCalls = 0
      let afterCalls = 0
      const local = await site(t, (request, response) => {
        if (request.url === '/data') {
          apiCalls++
          response.setHeader('Retry-After', '3600')
          if (status === 200) response.setHeader('cf-mitigated', 'challenge')
          response.writeHead(status).end('Fixture refusal')
        } else if (request.url === '/after') {
          afterCalls++
          response.end('This must not be requested')
        } else {
          response.setHeader('Content-Type', 'text/html')
          response.end(
            '<!doctype html><main>Fixture</main><script>(async () => { try { await fetch("/data"); } finally { await fetch("/after"); } })();</script>',
          )
        }
      })
      const good = await site(t, (_request, response) => response.end('<main>Unrelated fixture</main>'))
      const origin = 'https://site.test'
      const other = 'https://other.test'
      const origins = new Map([
        [origin, local],
        [other, good],
      ])
      const path = await stateFile(t)
      const first = await workerFixture(t, origins, path)
      const response = await first.request(origin)
      assert.equal(response.status, 200)
      assert.equal(response.headers.get('retry-after'), null)
      const result = (await response.json()) as { content: string; status: number }
      assert.equal(result.status, 200)
      assert.match(result.content, /<main>Fixture<\/main>/)
      assert.equal(apiCalls, 1)
      assert.equal(afterCalls, 0)
      assert.equal((await first.request(origin)).status, 504)
      assert.equal((await first.request(other)).status, 200, 'other queued work remains usable')
      await first.worker.close()
      const restarted = await workerFixture(t, origins, path)
      const cooling = await restarted.request(origin)
      assert.equal(cooling.status, 504)
      const failure = ((await cooling.json()) as { error: { code: string; retryAfterMs: number } }).error
      assert.equal(failure.code, 'CRAWL_DEADLINE_EXCEEDED')
      assert.ok(failure.retryAfterMs > 3500000)
      assert.equal(apiCalls, 1)
      assert.equal(afterCalls, 0)
    },
  )
}

for (const [resource, status] of [
  ['script', 403],
  ['stylesheet', 403],
  ['iframe', 403],
  ['fetch', 403],
  ['fetch', 404],
  ['fetch', 500],
  ['fetch', 503],
] as const) {
  await test(`${resource} ${status} leaves successful main-page downloads usable`, { timeout: 30000 }, async (t) => {
    let resourceCalls = 0
    const markup = {
      script: '<script src="/resource"></script>',
      stylesheet: '<link rel="stylesheet" href="/resource">',
      iframe: '<iframe src="/resource"></iframe>',
      fetch: '<script>fetch("/resource").catch(() => {})</script>',
    }[resource]
    const local = await site(t, (request, response) => {
      if (request.url === '/resource') {
        resourceCalls++
        // Reproduce the reported 403 with Retry-After: 0 as well as ordinary resource errors.
        if (status === 403) response.setHeader('Retry-After', '0')
        response.writeHead(status).end('Fixture resource error')
      } else {
        response.setHeader('Content-Type', 'text/html')
        response.end(`<!doctype html><main>Profile fixture</main>${request.url === '/page' ? markup : ''}`)
      }
    })
    const origin = 'https://site.test'
    const f = await workerFixture(t, new Map([[origin, local]]), await stateFile(t))
    const response = await f.request(origin + '/page')
    assert.equal(response.status, 200)
    const result = (await response.json()) as { content: string; status: number }
    assert.equal(result.status, 200)
    assert.match(result.content, /<main>Profile fixture<\/main>/)
    assert.equal(resourceCalls, 1, 'failed resources are not retried')
    assert.equal((await f.request(origin + '/other-page')).status, 200, 'later main pages remain usable')
  })
}

await test('a denied resource without a cooldown does not block other dependencies', { timeout: 30000 }, async (t) => {
  let deniedCalls = 0
  let allowedCalls = 0
  const local = await site(t, (request, response) => {
    if (request.url === '/denied') {
      deniedCalls++
      response.writeHead(403, { 'Retry-After': '0' }).end('Fixture resource denial')
    } else if (request.url === '/allowed') {
      allowedCalls++
      response.end('Loaded fixture data')
    } else {
      response.setHeader('Content-Type', 'text/html')
      response.end(`<!doctype html><main>Profile fixture</main><pre id="data"></pre><script>
        (async () => {
          await fetch('/denied').catch(() => {});
          await fetch('/denied').catch(() => {});
          document.getElementById('data').textContent = await (await fetch('/allowed')).text();
        })();
      </script>`)
    }
  })
  const origin = 'https://site.test'
  const f = await workerFixture(t, new Map([[origin, local]]), await stateFile(t))
  const response = await f.request(origin)
  assert.equal(response.status, 200)
  const result = (await response.json()) as { content: string }
  assert.match(result.content, /<pre id="data">Loaded fixture data<\/pre>/)
  assert.equal(deniedCalls, 1, 'page scripts cannot retry the denied resource')
  assert.equal(allowedCalls, 1, 'successful dependencies on the same origin still load')
})

await test('concurrent third-party denials save only their own cooldowns', { timeout: 30000 }, async (t) => {
  const resourceCalls = [0, 0]
  const resources = await Promise.all(
    resourceCalls.map((_, index) =>
      site(t, (_request, response) => {
        resourceCalls[index]++
        response.writeHead(429, { 'Retry-After': '3600' }).end('Fixture resource denial')
      }),
    ),
  )
  const page = await site(t, (_request, response) => {
    response.setHeader('Content-Type', 'text/html')
    response.end(
      `<!doctype html><main>Profile fixture</main><script>${JSON.stringify(resources)}.forEach(url => fetch(url).catch(() => {}))</script>`,
    )
  })
  const origin = 'https://page.test'
  const resourceOrigins = ['https://first.test', 'https://second.test']
  const origins = new Map([
    [origin, page],
    ...resourceOrigins.map((value, index) => [value, resources[index]] as const),
  ])
  const path = await stateFile(t)
  const first = await workerFixture(t, origins, path, 0, origin)
  assert.equal((await first.request(origin)).status, 200)
  assert.deepEqual(resourceCalls, [1, 1])
  await first.worker.close()
  const restarted = await workerFixture(t, origins, path, 0, origin)
  assert.equal((await restarted.request(origin)).status, 200, 'third-party cooldowns do not block the main origin')
  for (const resourceOrigin of resourceOrigins) assert.equal((await restarted.request(resourceOrigin)).status, 504)
  assert.deepEqual(resourceCalls, [1, 1], 'both cooldowns survive restart and skip embedded requests')
})

await test(
  'saved cooldowns also block page resources outside the navigation allowlist',
  { timeout: 30000 },
  async (t) => {
    let deniedCalls = 0
    const denied = await site(t, (_request, response) => {
      deniedCalls++
      response.writeHead(429, { 'Retry-After': '3600' }).end('Fixture refusal')
    })
    const page = await site(t, (_request, response) => {
      response.setHeader('Content-Type', 'text/html')
      response.end(`<!doctype html><main>Fixture</main><script>fetch(${JSON.stringify(denied + '/data')})</script>`)
    })
    const blockedOrigin = 'https://blocked.test'
    const pageOrigin = 'https://page.test'
    const origins = new Map([
      [blockedOrigin, denied],
      [pageOrigin, page],
    ])
    const path = await stateFile(t)
    const first = await workerFixture(t, origins, path)
    assert.equal((await first.request(blockedOrigin)).status, 502)
    await first.worker.close()
    const restarted = await workerFixture(t, origins, path, 0, pageOrigin)
    const response = await restarted.request(pageOrigin, [pageOrigin])
    assert.equal(response.status, 200)
    assert.match(((await response.json()) as { content: string }).content, /<main>Fixture<\/main>/)
    assert.equal(deniedCalls, 1, 'the page cannot contact an origin whose cooldown was restored')
  },
)

await test(
  'permitted redirect chains pace every visited origin and cancel pending waits',
  { timeout: 30000 },
  async (t) => {
    const arrivals: number[] = []
    const destination = await site(t, (request, response) => {
      if (request.url === '/landing') arrivals.push(Date.now())
      response.end('<main>Destination fixture</main>')
    })
    const middle = await site(t, (_request, response) =>
      response.writeHead(302, { Location: destination + '/landing' }).end(),
    )
    let entered: (() => void) | undefined
    const source = await site(t, (_request, response) => {
      response.writeHead(302, { Location: middle + '/redirect' }).end()
      entered?.()
    })
    const sourceOrigin = 'https://source.test'
    const middleOrigin = 'https://middle.test'
    const destinationOrigin = 'https://destination.test'
    const origins = new Map([
      [sourceOrigin, source],
      [middleOrigin, middle],
      [destinationOrigin, destination],
    ])
    const interval = 1500
    const f = await workerFixture(t, origins, await stateFile(t), interval)
    assert.equal((await f.request(destinationOrigin + '/landing')).status, 200)
    const firstFinished = Date.now()
    assert.equal((await f.request(sourceOrigin + '/start')).status, 200)
    const redirectedFinished = Date.now()
    assert.ok(arrivals[1] - firstFinished >= interval - 50, 'redirect must wait for the destination deadline')
    const status = (await (await f.status()).json()) as { sites: Record<string, { nextAt: number }> }
    for (const origin of origins.keys()) assert.ok(status.sites[origin].nextAt > redirectedFinished)
    assert.equal((await f.request(destinationOrigin + '/landing')).status, 200)
    assert.ok(arrivals[2] - redirectedFinished >= interval - 50, 'successful redirects must pace the next direct crawl')
    const started = new Promise<void>((resolve) => {
      entered = resolve
    })
    const cancel = new AbortController()
    const pending = f.request(sourceOrigin + '/start', [...origins.keys()], cancel.signal)
    const cancelled = assert.rejects(pending)
    await started
    cancel.abort()
    await cancelled
    let active = true
    for (let attempt = 0; attempt < 100 && active; attempt++) {
      active = ((await (await f.status()).json()) as { active: boolean }).active
      if (active) await delay(10)
    }
    assert.equal(active, false, 'cancellation must interrupt the pending pacing delay')
    assert.equal(arrivals.length, 3, 'a cancelled redirect must never reach its destination')
  },
)
