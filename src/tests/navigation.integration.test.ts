import { crawlFixture as crawl } from './worker-fixture.ts'
import assert from 'node:assert/strict'
import { createServer, type RequestListener } from 'node:http'
import { test } from 'node:test'

import { createChromlerSession, CrawlHttpError } from '../chromler.ts'
import { CrawlDiagnostics } from '../diagnostics.ts'
import { crawlFailureContext } from '../crawl-failure.ts'

async function withServer(handler: RequestListener, run: (url: string) => Promise<void>): Promise<void> {
  const server = createServer((request, response) => {
    if (request.url === '/favicon.ico') {
      response.writeHead(204).end()
      return
    }
    handler(request, response)
  })
  await new Promise<void>((resolve, reject) => {
    server.once('error', reject)
    server.listen(0, '127.0.0.1', resolve)
  })
  try {
    const address = server.address()
    assert.ok(address && typeof address !== 'string')
    await run(`http://127.0.0.1:${address.port}/`)
  } finally {
    server.closeAllConnections()
    await new Promise<void>((resolve) => server.close(() => resolve()))
  }
}

for (const status of [401, 403, 404, 406, 429]) {
  await test(`HTTP ${status} stops after one request even with retries configured`, { timeout: 30000 }, async () => {
    let requests = 0
    await withServer(
      (_request, response) => {
        requests += 1
        response.writeHead(status, { 'Retry-After': '120' }).end('Access limited')
      },
      async (url) => {
        await assert.rejects(crawl(url, { retries: 3 }), (error: unknown) => {
          assert.ok(error instanceof CrawlHttpError)
          assert.equal(error.status, status)
          assert.ok(error.statusText)
          assert.equal(error.url, url)
          assert.equal(error.retryAfterMs, 120000)
          return true
        })
        assert.equal(requests, 1)
      },
    )
  })
}

await test('HTTP 304 without a cached document fails without retrying', { timeout: 30000 }, async () => {
  let requests = 0
  await withServer(
    (_request, response) => {
      requests += 1
      response.writeHead(304).end()
    },
    async (url) => {
      await assert.rejects(crawl(url, { retries: 3 }))
      assert.equal(requests, 1)
    },
  )
})

await test('HTTP 503 retries after the server cooldown and returns recovered content', { timeout: 30000 }, async () => {
  const requestTimes: number[] = []
  await withServer(
    (_request, response) => {
      requestTimes.push(Date.now())
      if (requestTimes.length === 1) {
        response.writeHead(503, { 'Retry-After': '2' }).end('Try later')
      } else {
        response.writeHead(200, { 'Content-Type': 'text/html' }).end('<h1>Recovered</h1>')
      }
    },
    async (url) => {
      assert.match((await crawl(url, { retries: 1 })).content, /Recovered/)
      assert.equal(requestTimes.length, 2)
      assert.ok(requestTimes[1] - requestTimes[0] >= 1900)
    },
  )
})

await test('a long server cooldown is surfaced without retrying early', { timeout: 30000 }, async () => {
  let requests = 0
  await withServer(
    (_request, response) => {
      requests += 1
      response.writeHead(503, { 'Retry-After': '3600' }).end('Maintenance')
    },
    async (url) => {
      await assert.rejects(crawl(url, { retries: 2 }), (error: unknown) => {
        assert.ok(error instanceof CrawlHttpError)
        assert.equal(error.retryAfterMs, 3600000)
        return true
      })
      assert.equal(requests, 1)
    },
  )
})

await test('an explicit challenge header is not returned as successful content', { timeout: 30000 }, async () => {
  let requests = 0
  await withServer(
    (_request, response) => {
      requests += 1
      response.writeHead(200, { 'cf-mitigated': 'challenge' }).end('Verify your browser')
    },
    async (url) => {
      await assert.rejects(crawl(url, { retries: 2 }), (error: unknown) => {
        assert.match(String(error), /browser challenge/)
        assert.equal(crawlFailureContext(error).upstreamStatus, 200)
        assert.equal(crawlFailureContext(error).upstreamStatusText, 'OK')
        return true
      })
      assert.equal(requests, 1)
    },
  )
})

await test(
  'a navigation timeout retains main-document headers received before DOM readiness',
  { timeout: 10000 },
  async () => {
    await withServer(
      (_request, response) => {
        response.writeHead(200, 'Fixture OK', { 'Content-Type': 'text/html' }).end(`<!doctype html><script>
      const until = performance.now() + 3000;
      while (performance.now() < until) {}
    </script>`)
      },
      async (url) => {
        const session = await createChromlerSession({ fingerprintProfileId: 'native', retries: 0 })
        try {
          await assert.rejects(session.crawl(url, { pageLoadTimeoutMs: 250 }), (error: unknown) => {
            assert.match(String(error), /Navigation timeout of 250 ms exceeded/)
            assert.deepEqual(crawlFailureContext(error), {
              phase: 'navigation',
              upstreamStatus: 200,
              upstreamStatusText: 'Fixture OK',
            })
            return true
          })
        } finally {
          await session.close()
        }
      },
    )
  },
)

await test('a failed proxy cannot bypass the proxy for a loopback target', { timeout: 30000 }, async () => {
  let directRequests = 0
  await withServer(
    (_request, response) => {
      directRequests += 1
      response.writeHead(200).end('Direct connection leaked')
    },
    async (url) => {
      await assert.rejects(crawl(url, { proxyServer: 'socks5://127.0.0.1:1', retries: 0, pageLoadTimeoutMs: 5000 }))
      assert.equal(directRequests, 0)
    },
  )
})

await test(
  'page language tags agree with the HTTP language header without leaking quality weights',
  { timeout: 30000 },
  async () => {
    let acceptLanguage: string | undefined
    await withServer(
      (request, response) => {
        acceptLanguage = request.headers['accept-language']
        response.writeHead(200, { 'Content-Type': 'text/html' }).end(`<!doctype html><html><body>
        <pre id="languages"></pre><script>
          document.getElementById('languages').textContent = JSON.stringify(navigator.languages)
        </script></body></html>`)
      },
      async (url) => {
        const result = await crawl(url, { fingerprintProfileId: 'windows-de-1440', retries: 0 })
        assert.match(result.content, /<pre id="languages">\["de-DE","de"\]<\/pre>/)
        assert.equal(acceptLanguage, 'de-DE,de;q=0.9')
      },
    )
  },
)

await test('the rendered JSON viewer keeps its HTML without waiting for idle network activity', async () => {
  const diagnostics = new CrawlDiagnostics(15000)
  await withServer(
    (request, response) => {
      if (request.url === '/html')
        return response.writeHead(200, { 'Content-Type': 'text/html' }).end('<main>Ready</main>')
      if (request.url === '/refresh') response.setHeader('Refresh', '60; url=/html')
      response.setHeader('Content-Type', 'application/json; charset=utf-8')
      return response.end('{"title":"A  & B"}')
    },
    async (url) => {
      const session = await createChromlerSession({ diagnostics, retries: 0, timing: { networkIdleTimeMs: 20 } })
      diagnostics.demand()
      try {
        for (const [path, options] of [
          ['', {}],
          ['html', {}],
          ['selector', { expectedSelector: 'body pre' }],
          ['hook', { onPageReady: async () => {} }],
          ['refresh', {}],
        ] as const) {
          diagnostics.begin(url + path)
          const result = await session.crawl(url + path, options)
          const timings = diagnostics.snapshot().active!.timingsMs
          if (path === 'html') assert.match(result.content, /<main>Ready<\/main>/)
          else assert.match(result.content, /<pre\b[^>]*>\{"title":"A {2}&amp; B"\}<\/pre>/)
          assert.equal('network-idle' in timings, path !== '', path)
          assert.equal('page-ready' in timings, path === 'hook', path)
        }
      } finally {
        diagnostics.release()
        await session.close()
      }
    },
  )
})

await test('an optional network-idle timeout does not fail or repeat a loaded page', { timeout: 30000 }, async () => {
  let pageRequests = 0
  let streamStartedAt = 0
  await withServer(
    (request, response) => {
      if (request.url === '/stream') {
        // Keep response headers pending: Puppeteer counts a received response as idle.
        streamStartedAt = Date.now()
        return
      }
      pageRequests += 1
      response.writeHead(200, { 'Content-Type': 'text/html' }).end(`<!doctype html><html><body>
        <h1>Ready with a background connection</h1><script>fetch('/stream')</script></body></html>`)
    },
    async (url) => {
      const result = await crawl(url, { retries: 1 })
      assert.match(result.content, /Ready with a background connection/)
      assert.equal(pageRequests, 1)
      assert.ok(streamStartedAt > 0)
      assert.ok(Date.now() - streamStartedAt >= 4500)
    },
  )
})

for (const phase of ['initial-content', 'final-content'] as const) {
  await test(`a blocked ${phase} read times out without consuming the attempt budget`, { timeout: 15000 }, async () => {
    // A slow DOM accessor makes the real renderer's page.content() call stall deterministically.
    const stall = `const childNodes = Object.getOwnPropertyDescriptor(Node.prototype, 'childNodes').get;
      Object.defineProperty(document, 'childNodes', {get() {
        const until = performance.now() + 5000;
        while (performance.now() < until) {}
        return childNodes.call(this);
      }});`
    const diagnostics = new CrawlDiagnostics(15000)
    diagnostics.demand()
    let requests = 0
    await withServer(
      (_request, response) => {
        requests++
        response
          .writeHead(200, { 'Content-Type': 'text/html' })
          .end(
            '<!doctype html><html><body><main>Ready</main>' +
              (requests === 1 && phase === 'initial-content' ? `<script>${stall}</script>` : '') +
              '</body></html>',
          )
      },
      async (url) => {
        const session = await createChromlerSession({
          fingerprintProfileId: 'native',
          retries: 0,
          diagnostics,
          timing: { documentTimeoutMs: 250 },
          networkIdleTimeoutMs: 1,
        })
        try {
          diagnostics.begin(url)
          const startedAt = Date.now()
          await assert.rejects(
            session.crawl(url, {
              pageLoadTimeoutMs: 1000,
              deadlineMs: Date.now() + 4000,
              signal: AbortSignal.timeout(4000),
              onPageReady:
                phase === 'final-content'
                  ? async (page) => {
                      await page.evaluate(stall)
                    }
                  : undefined,
            }),
            (error: unknown) => {
              assert.match(String(error), /HTML read exceeded 250 ms/)
              assert.deepEqual(crawlFailureContext(error), {
                phase,
                upstreamStatus: 200,
                upstreamStatusText: 'OK',
              })
              return true
            },
          )
          assert.ok(Date.now() - startedAt < 2500, 'the read must not wait for the 4-second attempt deadline')
          assert.equal(diagnostics.snapshot().active?.phase, phase)
          assert.equal(requests, 1, 'the low-level session must leave retries to its owner')
          assert.equal(session.connected(), true)
          assert.match((await session.crawl(url)).content, /<main>Ready<\/main>/)
          assert.equal(requests, 2, 'subsequent work uses the same browser successfully')
        } finally {
          diagnostics.release()
          await session.close()
        }
      },
    )
  })
}

await test(
  'newly created and navigated iframe platforms agree with their parent page',
  { timeout: 30000 },
  async () => {
    await withServer(
      (request, response) => {
        if (request.url === '/frame') {
          response.writeHead(200, { 'Content-Type': 'text/html' }).end('<p>Frame content</p>')
          return
        }
        response.writeHead(200, { 'Content-Type': 'text/html' }).end(`<!doctype html><html><body>
        <pre id="frames"></pre><script>
          const frame = document.createElement('iframe')
          document.body.append(frame)
          const immediate = frame.contentWindow.navigator.platform
          const nestedFrame = frame.contentWindow.document.createElement('iframe')
          frame.contentWindow.document.body.append(nestedFrame)
          const nested = nestedFrame.contentWindow.navigator.platform
          const detachedNavigator = nestedFrame.contentWindow.navigator
          nestedFrame.remove()
          const detached = detachedNavigator.platform
          frame.onload = () => {
            document.getElementById('frames').textContent = JSON.stringify({
              parent: navigator.platform, immediate, nested, detached, navigated: frame.contentWindow.navigator.platform,
              parentOwnPlatform: Object.hasOwn(navigator, 'platform')
            })
          }
          frame.src = '/frame'
        </script></body></html>`)
      },
      async (url) => {
        const result = await crawl(url, { fingerprintProfileId: 'windows-de-1440', retries: 0 })
        const json = result.content.match(/<pre id="frames">([^<]+)<\/pre>/)?.[1]
        assert.ok(json)
        assert.deepEqual(JSON.parse(json), {
          parent: 'Win32',
          immediate: 'Win32',
          nested: 'Win32',
          detached: 'Win32',
          navigated: 'Win32',
          parentOwnPlatform: false,
        })
      },
    )
  },
)

await test('rendered and revalidated documents block popup scripts and links', { timeout: 15000 }, async () => {
  let children = 0
  let revalidated = false
  await withServer(
    (req, res) => {
      if (req.url === '/popup') {
        children++
        res.end('child')
        return
      }
      if (req.headers['if-none-match'] === '"popup-fixture"') {
        revalidated = true
        res.writeHead(304).end()
        return
      }
      res
        .writeHead(200, { 'Content-Type': 'text/html', 'Cache-Control': 'no-cache', ETag: '"popup-fixture"' })
        .end(
          '<a href="/popup" target="_blank">Open</a><main></main><script>document.querySelector("main").textContent=window.open("/popup") ? "opened" : "blocked"</script>',
        )
    },
    async (url) => {
      const session = await createChromlerSession({
        fingerprintProfileId: 'native',
        retries: 0,
        networkIdleTimeoutMs: 1,
      })
      try {
        for (let attempt = 0; attempt < 2; attempt++) {
          const result = await session.crawl(url, {
            onPageReady: async (page) => {
              await page.click('a')
              assert.equal((await page.browserContext().pages()).length, 1)
            },
          })
          assert.match(result.content, /<main>blocked<\/main>/)
        }
        assert.equal(revalidated, true)
        assert.equal(children, 0)
      } finally {
        await session.close()
      }
    },
  )
})
