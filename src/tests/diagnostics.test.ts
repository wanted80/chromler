import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { type Page } from 'puppeteer'
import { CrawlDiagnostics, boundedSnapshot, sanitizedUrl, MAX_SNAPSHOT_BYTES } from '../diagnostics.ts'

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
await test('snapshot bounds and URL redaction', () => {
  assert.equal(sanitizedUrl('data:text/plain,password'), '[redacted]')
  const snapshot = boundedSnapshot({ oversized: 'x'.repeat(100000) })
  assert.ok(Buffer.byteLength(snapshot) <= MAX_SNAPSHOT_BYTES)
  assert.match(snapshot, /"truncated":true/)
})
