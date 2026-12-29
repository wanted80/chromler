import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'

import { CrawlContentError } from '../content-validation.ts'
import { CrawlHttpError } from '../navigation.ts'
import { SitePolicy, WorkerError } from '../worker-policy.ts'

function httpError(status: number, after: string) {
  return new CrawlHttpError({
    status: () => status,
    statusText: () => 'Unavailable',
    url: () => 'https://example.test/',
    headers: () => ({ 'retry-after': after }),
  })
}

await test('site cooldowns survive worker restarts and expire without operator action', async () => {
  const folder = await mkdtemp(join(tmpdir(), 'chromler-policy-'))
  const path = join(folder, 'sites.json')
  try {
    const now = Date.now()
    const policy = new SitePolicy(path, 2000)
    await policy.record('https://example.test', httpError(429, '120'), { now })
    assert.throws(
      () => policy.assertAvailable('https://example.test', now + 1),
      (error: unknown) => error instanceof WorkerError && error.retryAfterMs === 119999,
    )
    assert.deepEqual(JSON.parse(await readFile(path, 'utf8')), {
      version: 2,
      sites: { 'https://example.test': { retryAt: now + 120000, nextAt: now + 2000, reason: 'rate-limited' } },
    })
    assert.equal(policy.assertAvailable('https://example.test', now + 120000), 0)
    await rm(path)
    const restarted = new SitePolicy(path)
    await restarted.load()
    assert.throws(
      () => restarted.assertAvailable('https://example.test', now + 1),
      (error: unknown) =>
        error instanceof WorkerError && error.code === 'SITE_COOLDOWN' && error.retryAfterMs === 119999,
    )
    assert.equal(restarted.assertAvailable('https://example.test', now + 120000), 0)
  } finally {
    await rm(folder, { recursive: true, force: true })
  }
})

await test('ordinary denials only pace later jobs when no server cooldown was supplied', async () => {
  for (const error of [
    undefined,
    httpError(403, '0'),
    httpError(406, '0'),
    new CrawlContentError('CONTENT_MISMATCH', 'https://example.test', 'Invalid body'),
  ]) {
    const policy = new SitePolicy(undefined, 2000)
    await policy.record('https://example.test', error, { now: 1000000 })
    assert.equal(policy.assertAvailable('https://example.test', 1001000), 1000)
    assert.equal(policy.assertAvailable('https://example.test', 1002000), 0)
  }
})

await test('challenge cooldowns survive restarts, preserve longer delays and expire automatically', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'challenge-policy-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const path = join(dir, 'policy.json')
  const origin = 'https://challenge.test'
  const challenge = (status: number, wait: number | null) =>
    new CrawlContentError('SITE_CHALLENGE', origin, 'Challenge', wait, status)
  const now = Date.now()
  const policy = new SitePolicy(path, 0)
  await policy.record(origin, challenge(403, null), { now })
  assert.equal(policy.snapshot()[origin].reason, 'challenge')
  const restarted = new SitePolicy(path, 0, 90000, 10000)
  await restarted.load()
  await restarted.record(origin, challenge(200, 5000), { now: now + 1000 })
  assert.equal(restarted.waitMs(origin, now), 60000)
  assert.equal(restarted.assertAvailable(origin, now + 60000), 0)
  assert.equal(restarted.responseDelay(challenge(503, null)), 10000)
  assert.equal(restarted.responseDelay(challenge(429, 30000)), 90000)
  assert.equal(restarted.responseDelay(challenge(429, 120000)), 120000)
  assert.equal(restarted.responseDelay(challenge(403, 120000)), 120000)
})

await test('Retry-After applies to denials and cannot shorten a saved cooldown', async () => {
  const policy = new SitePolicy(undefined, 2000)
  for (const status of [403, 406, 429, 503]) {
    const origin = `https://status${status}.test`
    await policy.record(origin, httpError(status, '3600'), { now: 1000000 })
    await policy.record(origin, httpError(status, '1'), { now: 1000001 })
    await policy.record(origin, undefined, { now: 1000002 })
    assert.throws(
      () => policy.assertAvailable(origin, 1000002),
      (error: unknown) => error instanceof WorkerError && error.retryAfterMs === 3599998,
    )
    assert.equal(policy.assertAvailable(origin, 4600000), 0)
  }
  await policy.record('https://rate.test', httpError(429, ''), { now: 1000000 })
  assert.throws(
    () => policy.assertAvailable('https://rate.test', 1000000),
    (error: unknown) => error instanceof WorkerError && error.retryAfterMs === 60000,
  )
})

await test('invalid policy files fail without rewriting or discarding saved state', async () => {
  const folder = await mkdtemp(join(tmpdir(), 'chromler-policy-invalid-'))
  const path = join(folder, 'sites.json')
  try {
    for (const data of [
      '{bad state',
      'null',
      '{"version":1,"sites":{}}',
      '{"version":2,"sites":{"https://example.test":null}}',
      JSON.stringify({
        version: 2,
        sites: {
          'https://valid.test': { retryAt: 0, nextAt: 0, reason: '' },
          'https://invalid.test': { retryAt: -1, nextAt: 0, reason: '' },
        },
      }),
    ]) {
      await writeFile(path, data)
      await assert.rejects(new SitePolicy(path).load())
      assert.equal(await readFile(path, 'utf8'), data)
    }
  } finally {
    await rm(folder, { recursive: true, force: true })
  }
})

await test('either policy copy can retain an active stop through a longer server cooldown', async (t) => {
  const folder = await mkdtemp(join(tmpdir(), 'policy-stop-'))
  t.after(() => rm(folder, { recursive: true, force: true }))
  const path = join(folder, 'sites.json')
  const now = Date.now()
  const origin = 'https://example.test'
  const stopped = { retryAt: now + 60000, nextAt: 0, reason: 'origin-recovery-exhausted' }
  const later = { retryAt: now + 120000, nextAt: 0, reason: 'server-cooldown' }
  for (const [first, second] of [
    [stopped, later],
    [later, stopped],
  ]) {
    await writeFile(path, JSON.stringify({ version: 2, sites: { [origin]: first } }))
    await writeFile(path + '.mirror', JSON.stringify({ version: 2, sites: { [origin]: second } }))
    const policy = new SitePolicy(path, 0)
    await policy.load()
    assert.equal(policy.recoveryDeadline(origin), later.retryAt)
    await policy.record(origin, httpError(429, '180'), { now })
    assert.equal(policy.recoveryDeadline(origin), now + 180000)
    await policy.record(origin, httpError(429, '60'), { now: now + 180001 })
    assert.equal(policy.recoveryDeadline(origin), 0)
  }
})

await test('a torn policy write keeps the longest deadlines and removes expired origins', async (t) => {
  const folder = await mkdtemp(join(tmpdir(), 'chromler-policy-torn-'))
  t.after(() => rm(folder, { recursive: true, force: true }))
  const path = join(folder, 'sites.json')
  const now = Date.now()
  const origin = 'https://example.test'
  const state = { retryAt: now + 60000, nextAt: now + 2000, reason: 'rate-limited' }
  await writeFile(
    path,
    JSON.stringify({
      version: 2,
      sites: { [origin]: state, 'https://old.test': { retryAt: 1, nextAt: 1, reason: '' } },
    }),
  )
  await writeFile(
    path + '.mirror',
    JSON.stringify({ version: 2, sites: { [origin]: { ...state, retryAt: now + 30000, nextAt: now + 3000 } } }),
  )
  const policy = new SitePolicy(path)
  await policy.load()
  assert.deepEqual(policy.snapshot(), { [origin]: { ...state, nextAt: now + 3000 } })
  assert.equal(await readFile(path, 'utf8'), await readFile(path + '.mirror', 'utf8'))
  assert.equal(policy.coolingSiteCount(), 1)
  assert.deepEqual(policy.snapshot(0), {})
})
