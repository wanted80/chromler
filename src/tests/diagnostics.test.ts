import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { readFile } from 'node:fs/promises'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { type Page } from 'puppeteer'
import { CrawlDiagnostics, boundedSnapshot, sanitizedUrl, MAX_SNAPSHOT_BYTES } from '../diagnostics.ts'
import { DEFAULT_BROWSER_FINGERPRINT_PROFILE } from '../chromler.ts'
import { runBrowserDiagnostic } from '../internal/browser-diagnostics.ts'
import { DEFAULT_CREEPJS_CHECK_TARGETS } from '../internal/creepjs.ts'
import { DEFAULT_SANNYSOFT_URL } from '../internal/sannysoft.ts'
import { parseRuntimeConfig } from '../runtime-config.ts'
import { createWorker } from '../worker.ts'

await test('operator observations redact redirect details in completed and partial reports', async (t) => {
  const config = parseRuntimeConfig(await readFile('config.example.jsonc', 'utf8'))
  const worker = await createWorker({
    checkVpn: async () => {
      throw new Error('No tunnel in fixture')
    },
  })
  t.after(() => worker.close())
  for (const command of ['sannysoft', 'creepjs'] as const) {
    const urls =
      command === 'sannysoft' ? [DEFAULT_SANNYSOFT_URL] : DEFAULT_CREEPJS_CHECK_TARGETS.map((target) => target.url)
    let pages = 0
    const report = await runBrowserDiagnostic(
      command,
      urls.map((url) => new URL(url).origin),
      {
        browserStatus: worker.browserStatus,
        submit: async ({ url }) => {
          if (pages++) throw new Error('Fixture interruption')
          return {
            targetUrl: url,
            finalUrl: 'https://example.test/hidden-path?private-query=1#private-fragment',
            status: 200,
            content: '<table><tr><td>Permissions</td><td class="result passed">ok</td></tr></table>',
            browserRuntimeInfo: { name: 'fixture', version: '1', versionString: 'fixture/1', executablePath: null },
            browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
          }
        },
      },
      config,
    )
    assert.equal('completedPages' in report, command === 'creepjs')
    assert.equal(report.observations[0].url, 'https://example.test/…')
    assert.doesNotMatch(JSON.stringify(report), /hidden-path|private-query|private-fragment/)
  }
})

await test('inactive observations create no records; mid-crawl demand attaches and expiry releases listeners/data', async () => {
  // oxlint-disable-next-line typescript/no-unsafe-class-instance-assignment -- This fixture exercises only the page's event listeners.
  const page = new EventEmitter() as EventEmitter & Page
  const diagnostics = new CrawlDiagnostics(45)
  diagnostics.begin('https://user:password@catalog.example/private/token?secret=1#hidden')
  diagnostics.setPage(page)
  page.emit('request')
  assert.equal(page.listenerCount('request'), 0)
  assert.deepEqual(diagnostics.snapshot(), { active: null, latest: null })
  diagnostics.setPhase('navigation')
  diagnostics.demand()
  assert.equal(page.listenerCount('request'), 1)
  assert.equal(diagnostics.snapshot().active?.resources.requested, 0)
  page.emit('request')
  assert.equal(diagnostics.snapshot().active?.resources.requested, 1)
  assert.equal(diagnostics.snapshot().active?.phase, 'navigation')
  assert.equal(diagnostics.snapshot().active?.url, 'https://catalog.example/…')
  for (let i = 0; i < 5; i++) diagnostics.demand()
  assert.equal(page.listenerCount('request'), 1)
  await delay(65)
  assert.equal(page.listenerCount('request'), 0)
  assert.equal(diagnostics.active, false)
  assert.deepEqual(diagnostics.snapshot(), { active: null, latest: null })
  diagnostics.demand()
  page.emit('pageerror', new Error('sensitive'))
  diagnostics.finish({ code: 'CRAWL_FAILED' })
  assert.equal(diagnostics.snapshot().latest?.resources.pageErrors, 1)
  assert.doesNotMatch(JSON.stringify(diagnostics.snapshot()), /sensitive|password|secret|token/)
  diagnostics.release()
  assert.deepEqual(diagnostics.snapshot(), { active: null, latest: null })
})

await test('navigation timing includes both sides of a response body read', (t) => {
  let now = 0
  t.mock.method(performance, 'now', () => now)
  const diagnostics = new CrawlDiagnostics(3000)
  t.after(() => diagnostics.release())
  diagnostics.demand()
  diagnostics.begin('https://catalog.example/photo.jpg')
  diagnostics.setPhase('navigation')
  now += 905
  diagnostics.setPhase('response-body')
  now += 195
  diagnostics.setPhase('navigation')
  now += 25
  diagnostics.finish({ code: 'OK' })
  assert.deepEqual(diagnostics.snapshot().latest?.timingsMs, {
    readiness: 0,
    navigation: 930,
    'response-body': 195,
    observedTotal: 1125,
  })

  diagnostics.begin('https://catalog.example/next')
  now += 0.6
  diagnostics.setPhase('navigation')
  now += 0.6
  diagnostics.finish({ code: 'OK' })
  const { observedTotal, ...phases } = diagnostics.snapshot().latest!.timingsMs
  assert.equal(observedTotal, 1)
  assert.equal(
    Object.values(phases).reduce((sum, ms) => sum + ms, 0),
    observedTotal,
  )
})

await test('snapshot bounds and URL redaction', () => {
  assert.equal(sanitizedUrl('data:text/plain,password'), '[redacted]')
  const snapshot = boundedSnapshot({ oversized: 'x'.repeat(100000) })
  assert.ok(Buffer.byteLength(snapshot) <= MAX_SNAPSHOT_BYTES)
  assert.match(snapshot, /"truncated":true/)
})
