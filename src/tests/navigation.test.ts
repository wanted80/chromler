import assert from 'node:assert/strict'
import { test } from 'node:test'

import { canRetry, CrawlHttpError, MAX_RETRY_DELAY_MS, parseRetryAfter } from '../navigation.ts'

await test('HTTP 522 retries respect the configured upper bound on Retry-After', () => {
  const failure = (seconds: string) =>
    new CrawlHttpError({
      status: () => 522,
      statusText: () => 'Connection timed out',
      headers: () => ({ 'retry-after': seconds }),
      url: () => 'https://fixture.test/',
    })
  assert.equal(canRetry(failure('120')), true)
  assert.equal(canRetry(failure('121')), false)
  assert.equal(canRetry(failure('120'), 30000), false)
})

await test('Retry-After accepts seconds and HTTP dates without shortening long cooldowns', () => {
  const now = Date.parse('Mon, 07 Sep 2026 10:00:00 GMT')
  assert.equal(parseRetryAfter('120', now), 120000)
  assert.equal(parseRetryAfter('Mon, 07 Sep 2026 10:02:00 GMT', now), 120000)
  assert.equal(parseRetryAfter('Mon, 07 Sep 2026 09:00:00 GMT', now), 0)
  assert.equal(parseRetryAfter('0', now), 0)
  assert.equal(parseRetryAfter('9'.repeat(400), now), Number.MAX_SAFE_INTEGER)
  assert.ok((parseRetryAfter('86400', now) ?? 0) > MAX_RETRY_DELAY_MS)
  for (const value of [undefined, '', 'invalid', '-1', '1.5']) {
    assert.equal(parseRetryAfter(value, now), null)
  }
})
