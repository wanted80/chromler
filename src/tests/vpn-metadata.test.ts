import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as wait } from 'node:timers/promises'
import { VpnMetadataCoordinator, type MetadataObservation, type VpnRole } from '../vpn-metadata.ts'
import { vpnMetadataDefaults, verificationDefaults } from '../operational-settings.ts'
import { createHttpVpnStatusServer } from '../http-vpn-status.ts'
import { WorkerError } from '../worker-policy.ts'
import type { MetadataService } from '../vpn-metadata-transport.ts'

const IP = '192.0.2.1'
const missing = (): MetadataObservation => ({
  healthy: true,
  version: 'one',
  providerIp: '',
  countries: ['Netherlands'],
  metadata: { public_ip: '', country: '' },
})
const native = (): MetadataObservation => ({
  ...missing(),
  providerIp: IP,
  metadata: { public_ip: IP, country: 'Netherlands' },
})
const result = { healthy: true, exitIp: IP, country: 'Netherlands', countryCode: 'nl' }

async function fixture(t: TestContext, persist = false) {
  let now = Date.now()
  const observations = { browser: missing(), http: missing() }
  const calls: { role: VpnRole; service: MetadataService }[] = []
  const logs: string[] = []
  let response = async (_role: VpnRole, service: MetadataService, _signal: AbortSignal): Promise<Response> =>
    new Response(service === 'ipify' ? IP : JSON.stringify({ ip: IP, country: 'Netherlands', country_iso: 'NL' }))
  const directory = persist ? await mkdtemp(join(tmpdir(), 'vpn-metadata-')) : undefined
  if (directory) t.after(() => rm(directory, { recursive: true, force: true }))
  const options = {
    path: directory ? join(directory, 'sites.json') : undefined,
    now: () => now,
    timing: { ...vpnMetadataDefaults },
    observe: async (role: VpnRole) => structuredClone(observations[role]),
    request: async (role: VpnRole, service: MetadataService, signal: AbortSignal) => {
      calls.push({ role, service })
      return response(role, service, signal)
    },
    log: (message: string) => logs.push(message),
    verification: {
      ...verificationDefaults,
      expectedIps: [] as string[],
      forbiddenIps: [] as string[],
      cacheMs: 60000,
    },
  }
  const coordinator = new VpnMetadataCoordinator(options)
  t.after(() => coordinator.close())
  return {
    coordinator,
    options,
    observations,
    calls,
    logs,
    advance: (ms: number) => {
      now += ms
    },
    respond: (handler: typeof response) => {
      response = handler
    },
    now: () => now,
  }
}

await test('missing metadata recovers automatically after sustained health and coalesces concurrent guards', async (t) => {
  const f = await fixture(t)
  await assert.rejects(f.coordinator.check('browser'), /metadata pending/)
  f.advance(59999)
  await assert.rejects(f.coordinator.check('browser'))
  assert.equal(f.calls.length, 0)
  f.advance(1)
  assert.deepEqual(
    await Promise.all(Array.from({ length: 10 }, () => f.coordinator.check('browser'))),
    Array.from({ length: 10 }, () => ({ ...result })),
  )
  assert.deepEqual(f.calls, [
    { role: 'browser', service: 'ipify' },
    { role: 'browser', service: 'ifconfig' },
  ])
  assert.equal(f.coordinator.snapshot('browser').source, 'recovered')
  assert.deepEqual(f.coordinator.status('browser'), result)
  for (let i = 0; i < 20; i++) f.coordinator.snapshot('browser')
  assert.equal(f.calls.length, 2, 'status and diagnostics are cached')
})

await test('native HTTP metadata requires no external lookups; native browser retains its existing verification cache', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  f.observations.http = native()
  await f.coordinator.tick()
  assert.equal(f.calls.length, 0)
  await f.coordinator.check('http')
  assert.equal(f.coordinator.snapshot('http').verified, false)
  assert.equal(f.coordinator.snapshot('browser').verified, false)
  await f.coordinator.check('browser')
  assert.equal(f.coordinator.snapshot('browser').verified, true)
  await f.coordinator.check('browser')
  const logs = f.logs.length
  await f.coordinator.tick()
  assert.equal(f.logs.length, logs, 'unchanged healthy checks do not repeat logs')
  assert.deepEqual(f.calls, [{ role: 'browser', service: 'ipify' }])
})

await test('browser logs confirm independent verification after recovery without repeating routine refreshes', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  await f.coordinator.check('browser')
  assert.match(f.logs.at(-1)!, /"verified":true/)
  const before = f.logs.length
  f.advance(61000)
  await f.coordinator.check('browser')
  assert.equal(f.logs.length, before)

  f.observations.browser.healthy = false
  await assert.rejects(f.coordinator.check('browser'), { code: 'VPN_UNAVAILABLE' })
  f.observations.browser.healthy = true
  f.advance(2000)
  await f.coordinator.check('browser')
  assert.equal(f.logs.length, before + 3)
  assert.match(f.logs.at(-3)!, /"healthy":false/)
  assert.match(f.logs.at(-2)!, /"healthy":true,"verified":false/)
  assert.match(f.logs.at(-1)!, /"healthy":true,"verified":true/)
})

for (const cacheMs of [0, 60000]) {
  await test(`explicit exit verification reports its own outcome with cacheMs=${cacheMs}`, async (t) => {
    const f = await fixture(t)
    f.options.verification.cacheMs = cacheMs
    f.observations.browser = native()
    const verify = () => f.coordinator.checkWithWait('browser', 0, new AbortController().signal)
    const checked = await verify()
    assert.equal(checked.verified, true)
    assert.equal(checked.verifiedAt, f.now())
    assert.equal(f.coordinator.snapshot('browser').verified, cacheMs > 0)
    f.advance(1100)
    f.respond(async () => new Response(null, { status: 429, headers: { 'Retry-After': '90' } }))
    for (let i = 0; i < 2; i++)
      await assert.rejects(
        verify(),
        (error) =>
          error instanceof WorkerError && error.code === 'VPN_UNAVAILABLE' && (error.retryAfterMs ?? 0) > 80000,
      )
    if (cacheMs) assert.deepEqual(await f.coordinator.check('browser'), result)
    assert.equal(f.calls.length, 2)
  })
}

await test('verification expiring during observation never starts a provider lookup', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  await f.coordinator.check('browser', true)
  f.advance(1100)
  let observed = false
  t.mock.method(f.options, 'observe', async () => {
    await wait(100)
    observed = true
    return native()
  })
  f.respond(async () => new Response(null, { status: 429, headers: { 'Retry-After': '90' } }))
  await assert.rejects(f.coordinator.checkWithWait('browser', 15, new AbortController().signal), {
    code: 'VPN_UNAVAILABLE',
    message: 'VPN verification timed out',
  })
  assert.equal(observed, false)
  // An ordinary caller can still join the observation and use its valid cache.
  assert.deepEqual(await f.coordinator.check('browser'), result)
  assert.equal(observed, true)
  assert.equal(f.calls.length, 1)
  assert.equal(f.coordinator.snapshot('browser').nextRetryAt, null)
})

await test('an expired queued check consumes no provider slot and cannot cool down the other role', async (t) => {
  const f = await fixture(t)
  f.options.timing.ipifyIntervalMs = 80
  f.observations.browser = native()
  f.observations.http = native()
  f.respond(async (role) =>
    role === 'http' ? new Response(IP) : new Response(null, { status: 429, headers: { 'Retry-After': '90' } }),
  )
  await f.coordinator.check('http', true)
  await assert.rejects(f.coordinator.checkWithWait('browser', 15, new AbortController().signal), {
    message: 'VPN verification timed out',
  })
  await wait(100)
  f.advance(100)
  assert.equal(f.coordinator.snapshot('browser').nextRetryAt, null)
  assert.deepEqual(await f.coordinator.check('http', true), result)
  assert.deepEqual(
    f.calls.map(({ role }) => role),
    ['http', 'http'],
  )
})

await test('a background check still uses the shared slot after an operator times out', async (t) => {
  const f = await fixture(t)
  f.options.timing.ipifyIntervalMs = 80
  f.observations.browser = native()
  f.observations.http = native()
  await f.coordinator.check('http', true)
  const operator = assert.rejects(f.coordinator.checkWithWait('browser', 15, new AbortController().signal), {
    message: 'VPN verification timed out',
  })
  const background = f.coordinator.check('browser')
  await operator
  assert.deepEqual(await background, result)
  assert.deepEqual(
    f.calls.map(({ role }) => role),
    ['http', 'browser'],
  )
})

await test('one cancelled waiter leaves a shared lookup failure observable by other callers', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  const caller = new AbortController()
  let started!: () => void
  const entered = new Promise<void>((resolve) => {
    started = resolve
  })
  let release!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  f.respond(async () => {
    started()
    await gate
    return new Response(null, { status: 429, headers: { 'Retry-After': '90' } })
  })
  const first = assert.rejects(f.coordinator.check('browser', true, caller.signal), { name: 'AbortError' })
  await entered
  const second = assert.rejects(f.coordinator.check('browser', true), { code: 'VPN_UNAVAILABLE' })
  caller.abort()
  await first
  release()
  await second
  assert.equal(f.calls.length, 1)
  assert.ok(f.coordinator.snapshot('browser').nextRetryAt! > f.now() + 80000)
})

await test('a fresh caller joining background revalidation cannot inherit its cache fallback', async (t) => {
  const f = await fixture(t)
  await f.coordinator.tick()
  f.advance(60000)
  await f.coordinator.check('browser')
  f.advance(30000)
  let release!: (response: Response) => void
  let begin!: () => void
  const lookup = new Promise<Response>((resolve) => {
    release = resolve
  })
  const started = new Promise<void>((resolve) => {
    begin = resolve
  })
  f.respond(() => {
    begin()
    return lookup
  })
  const ordinary = f.coordinator.check('browser')
  await started
  const explicit = f.coordinator.check('browser', true)
  await wait(1)
  release(new Response(null, { status: 429, headers: { 'Retry-After': '90' } }))
  await assert.rejects(explicit, { code: 'VPN_UNAVAILABLE' })
  assert.deepEqual(await ordinary, result)
  assert.equal(f.calls.length, 3)
})

await test('short standalone checks can use a health streak observed between invocations', async (t) => {
  const f = await fixture(t)
  f.observations.http = { ...missing(), healthySince: f.now() }
  await assert.rejects(
    f.coordinator.checkWithWait('http', 1000, new AbortController().signal),
    /sustained tunnel health/,
  )
  assert.equal(f.calls.length, 0)

  f.advance(f.options.timing.recoveryDelayMs)
  const restarted = new VpnMetadataCoordinator(f.options)
  t.after(() => restarted.close())
  const verified = await restarted.checkWithWait('http', 1000, new AbortController().signal)
  assert.equal(verified.verified, true)
  assert.equal(verified.exitIp, IP)
  assert.deepEqual(f.calls, [
    { role: 'http', service: 'ipify' },
    { role: 'http', service: 'ifconfig' },
  ])
})

await test('shared pacing limits ifconfig across both roles and survives a restart', async (t) => {
  const f = await fixture(t, true)
  await f.coordinator.tick()
  f.advance(60000)
  await f.coordinator.check('browser')
  f.advance(1000)
  await assert.rejects(f.coordinator.check('http'))
  assert.equal(f.calls.filter((c) => c.service === 'ifconfig').length, 1)
  const restarted = new VpnMetadataCoordinator(f.options)
  t.after(() => restarted.close())
  await assert.rejects(restarted.check('browser'))
  assert.throws(() => restarted.status('browser'), 'success is not trusted across restarts')
  f.advance(60000)
  await restarted.check('browser')
  assert.equal(f.calls.filter((c) => c.service === 'ifconfig').length, 2)
})

await test('recovered exits revalidate every 30 seconds, reuse country only for a matching fresh exit, and expire at 60', async (t) => {
  const f = await fixture(t)
  await f.coordinator.tick()
  f.advance(60000)
  await f.coordinator.check('browser')
  f.advance(30000)
  await f.coordinator.check('browser')
  assert.equal(f.calls.filter((c) => c.service === 'ifconfig').length, 1)
  f.respond(async () => {
    throw new Error('connection failed')
  })
  f.advance(30000)
  assert.deepEqual(await f.coordinator.check('browser'), result)
  f.advance(30000)
  await assert.rejects(f.coordinator.check('browser'))
  assert.throws(() => f.coordinator.status('browser'))
})

await test('failed recovery backs off 60, 120, 240 then 300 seconds and persists deadlines', async (t) => {
  const f = await fixture(t, true)
  await f.coordinator.tick()
  f.advance(60000)
  f.respond(async () => {
    throw new Error('connection failed')
  })
  for (const delay of [60000, 120000, 240000, 300000, 300000]) {
    await assert.rejects(f.coordinator.check('browser'))
    assert.equal(f.coordinator.snapshot('browser').nextRetryAt, f.now() + delay)
    const count = f.calls.length
    await assert.rejects(f.coordinator.check('browser', true))
    assert.equal(f.calls.length, count)
    f.advance(delay)
  }
  const stored = JSON.parse(await readFile(f.options.path + '.vpn-metadata', 'utf8')) as {
    roles: { browser: { retryAt: number } }
  }
  assert.ok(stored.roles.browser.retryAt > 0)
})

for (const response of [
  { status: 403, challenge: false },
  { status: 429, challenge: false },
  { status: 503, challenge: false },
  { status: 200, challenge: true },
]) {
  await test(`lookup ${response.status}${response.challenge ? ' challenge' : ''} preserves Retry-After across roles, exits and restarts even with a failed body`, async (t) => {
    const f = await fixture(t, true)
    f.observations.browser = native()
    f.observations.http = native()
    f.respond(
      async () =>
        new Response(
          new ReadableStream({
            start(controller) {
              controller.error(new Error('fixture stream failure'))
            },
          }),
          {
            status: response.status,
            headers: { 'retry-after': '600', ...(response.challenge ? { 'cf-mitigated': 'challenge' } : {}) },
          },
        ),
    )
    await assert.rejects(f.coordinator.check('browser', true))
    f.advance(1000)
    const restarted = new VpnMetadataCoordinator(f.options)
    t.after(() => restarted.close())
    f.observations.http = {
      ...native(),
      version: 'replacement',
      providerIp: '192.0.2.2',
      metadata: { public_ip: '192.0.2.2', country: 'Netherlands' },
    }
    await assert.rejects(restarted.check('browser', true))
    await assert.rejects(restarted.check('http', true))
    assert.equal(f.calls.length, 1)
    const policy = JSON.parse(await readFile(f.options.path + '.vpn-lookup', 'utf8')) as {
      version: number
      sites: Record<string, { retryAt: number }>
    }
    assert.equal(policy.version, 2)
    assert.ok(policy.sites['https://api.ipify.org'].retryAt > f.now() + 590000)
  })
}

for (const change of ['provider', 'applied', 'health', 'metadata'] as const) {
  await test('discards in-flight recovery after ' + change + ' changes', async (t) => {
    const f = await fixture(t)
    await f.coordinator.tick()
    f.advance(60000)
    f.respond(async (_role, service) => {
      if (service === 'ifconfig') {
        if (change === 'provider') f.observations.browser.providerIp = '192.0.2.2'
        if (change === 'applied') f.observations.browser.version = 'new file with same contents'
        if (change === 'health') f.observations.browser.healthy = false
        if (change === 'metadata') f.observations.browser.metadata = { public_ip: '', country: 'Sweden' }
      }
      return new Response(
        service === 'ipify' ? IP : JSON.stringify({ ip: IP, country: 'Netherlands', country_iso: 'NL' }),
      )
    })
    await assert.rejects(f.coordinator.check('browser'))
    assert.throws(() => f.coordinator.status('browser'))
  })
}

await test('rejects malformed, conflicting and disallowed native evidence without recovery traffic', async (t) => {
  for (const observation of [
    { ...native(), providerIp: 'invalid' },
    { ...native(), metadata: { public_ip: '192.0.2.2', country: 'Netherlands' } },
    { ...missing(), metadata: {} },
    { ...missing(), metadata: { public_ip: '', country: 'Japan' } },
  ]) {
    const f = await fixture(t)
    f.observations.browser = observation
    await assert.rejects(f.coordinator.check('browser'))
    f.advance(120000)
    await assert.rejects(f.coordinator.check('browser'))
    assert.equal(f.calls.length, 0)
  }
})

await test('rejects mismatched independent IP/country and preserves browser exit restrictions', async (t) => {
  for (const value of [
    { ip: '192.0.2.2', country: 'Netherlands', country_iso: 'NL' },
    { ip: IP, country: 'Sweden', country_iso: 'SE' },
    { ip: IP, country: 'Netherlands', country_iso: 'SE' },
    { ip: IP, country: 'Netherlands' },
  ]) {
    const f = await fixture(t)
    await f.coordinator.tick()
    f.advance(60000)
    f.respond(async (_role, service) => new Response(service === 'ipify' ? IP : JSON.stringify(value)))
    await assert.rejects(f.coordinator.check('browser'))
    assert.throws(() => f.coordinator.status('browser'))
  }
  const f = await fixture(t)
  f.options.verification.forbiddenIps.push(IP)
  await f.coordinator.tick()
  f.advance(60000)
  await assert.rejects(f.coordinator.check('browser'))
  assert.equal(f.calls.length, 1)
})

await test('requests and response bodies have bounded deadlines and size', async (t) => {
  for (const mode of ['oversize', 'stall', 'headers'] as const) {
    const f = await fixture(t)
    f.options.timing.requestTimeoutMs = 20
    await f.coordinator.tick()
    f.advance(60000)
    f.respond(async () => {
      if (mode === 'headers') return new Promise(() => undefined)
      return mode === 'oversize' ? new Response('x'.repeat(16385)) : new Response(new ReadableStream())
    })
    const keepAlive = setTimeout(() => undefined, 1000)
    try {
      await assert.rejects(f.coordinator.check('browser'))
    } finally {
      clearTimeout(keepAlive)
    }
    assert.equal(f.calls.length, 1)
  }
})

await test('unhealthy connectivity interrupts the sustained-health window and alone authorizes tunnel recovery', async (t) => {
  const f = await fixture(t)
  await assert.rejects(f.coordinator.check('browser'), (e) => e instanceof WorkerError && !e.recoveryEligible)
  f.advance(59999)
  f.observations.browser.healthy = false
  await assert.rejects(f.coordinator.check('browser'), (e) => e instanceof WorkerError && e.recoveryEligible)
  f.observations.browser.healthy = true
  f.advance(1)
  await assert.rejects(f.coordinator.check('browser'))
  assert.equal(f.calls.length, 0)
})

await test('corrupt persisted state fails closed without provider traffic', async (t) => {
  const f = await fixture(t, true)
  await writeFile(f.options.path + '.vpn-metadata', '{bad')
  await assert.rejects(f.coordinator.load())
  await assert.rejects(f.coordinator.check('browser'))
  assert.equal(f.calls.length, 0)
})

await test('native browser verification cannot use an expired independent check during a provider cooldown', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  await f.coordinator.check('browser')
  f.advance(60000)
  f.respond(async () => new Response('limited', { status: 429, headers: { 'retry-after': '600' } }))
  await assert.rejects(f.coordinator.check('browser'))
  await assert.rejects(f.coordinator.check('browser'))
  assert.equal(f.calls.length, 2)
})

await test('a polled tunnel interruption invalidates an in-flight result even if the original evidence returns', async (t) => {
  const f = await fixture(t)
  await f.coordinator.tick()
  f.advance(60000)
  let release!: () => void
  let started!: () => void
  const entered = new Promise<void>((resolve) => {
    started = resolve
  })
  f.respond(async (_role, service) => {
    if (service === 'ifconfig') {
      started()
      await new Promise<void>((resolve) => {
        release = resolve
      })
    }
    return new Response(
      service === 'ipify' ? IP : JSON.stringify({ ip: IP, country: 'Netherlands', country_iso: 'NL' }),
    )
  })
  const recovery = f.coordinator.check('browser')
  const rejected = assert.rejects(recovery)
  await entered
  f.observations.browser.healthy = false
  await assert.rejects(f.coordinator.check('browser'))
  f.observations.browser.healthy = true
  release()
  await rejected
  assert.throws(() => f.coordinator.status('browser'))
})

await test('shutdown aborts recovery and a cancelled caller cannot cancel the shared role check', async (t) => {
  const f = await fixture(t)
  await f.coordinator.tick()
  f.advance(60000)
  let started!: () => void
  const entered = new Promise<void>((resolve) => {
    started = resolve
  })
  let aborted = false
  f.respond(async (_role, _service, signal) => {
    started()
    await new Promise<void>((_resolve, reject) =>
      signal.addEventListener(
        'abort',
        () => {
          aborted = true
          reject(signal.reason)
        },
        { once: true },
      ),
    )
    return new Response(IP)
  })
  const caller = new AbortController()
  const check = assert.rejects(f.coordinator.check('browser', false, caller.signal))
  await entered
  caller.abort()
  await check
  assert.equal(aborted, false)
  await f.coordinator.close()
  assert.equal(aborted, true)
  assert.throws(() => f.coordinator.status('browser'))
})

await test('both roles make progress when their recovery and revalidation deadlines coincide', async (t) => {
  const f = await fixture(t)
  f.options.timing.ipifyIntervalMs = 1
  await f.coordinator.tick()
  f.advance(60000)
  const first = await Promise.allSettled(['browser', 'http'].map((role) => f.coordinator.check(role as VpnRole)))
  assert.equal(first[0].status, 'fulfilled')
  assert.equal(first[1].status, 'rejected')
  f.advance(30000)
  await f.coordinator.check('browser')
  f.advance(30000)
  const second = await Promise.allSettled(['browser', 'http'].map((role) => f.coordinator.check(role as VpnRole)))
  assert.deepEqual(
    second.map((entry) => entry.status),
    ['fulfilled', 'fulfilled'],
  )
  assert.equal(f.calls.filter((call) => call.service === 'ifconfig').length, 2)
})

await test('a failed control/evidence read never inherits permission to rotate from an earlier health failure', async (t) => {
  const f = await fixture(t)
  f.observations.browser.healthy = false
  await assert.rejects(f.coordinator.check('browser'), (e) => e instanceof WorkerError && e.recoveryEligible)
  f.options.observe = async () => {
    throw new Error('control read failed')
  }
  await assert.rejects(f.coordinator.check('browser'), (e) => e instanceof WorkerError && !e.recoveryEligible)
})

await test('HTTP status retains its envelope and cached reads while applied HTTP settings change independently', async (t) => {
  const f = await fixture(t)
  const server = createHttpVpnStatusServer(async () => f.coordinator.status('http'))
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  t.after(async () => {
    server.closeAllConnections()
    await new Promise<void>((resolve) => server.close(() => resolve()))
  })
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  const url = 'http://127.0.0.1:' + address.port + '/status'
  assert.equal((await fetch(url)).status, 503)
  assert.equal(f.calls.length, 0)
  await assert.rejects(f.coordinator.check('http'))
  f.advance(60000)
  await f.coordinator.check('http')
  assert.deepEqual(await (await fetch(url)).json(), result)
  assert.equal(f.calls.length, 2)
  f.observations.http = { ...native(), countries: ['Sweden'], metadata: { public_ip: IP, country: 'Sweden' } }
  await f.coordinator.tick()
  assert.deepEqual(await (await fetch(url)).json(), { ...result, country: 'Sweden', countryCode: 'se' })
  assert.equal(f.calls.length, 2, 'applied native country changes need no extra lookup')
  f.observations.http.healthy = false
  await assert.rejects(f.coordinator.check('http'))
  const failed = await fetch(url)
  assert.equal(failed.status, 503)
  assert.deepEqual(await failed.json(), {
    error: { code: 'VPN_UNAVAILABLE', message: 'HTTP VPN tunnel or local evidence unavailable', retryAfterMs: null },
  })
})

await test('a forbidden independent IP invalidates a still-cached verification', async (t) => {
  const f = await fixture(t)
  f.observations.browser = native()
  f.options.verification.forbiddenIps.push('192.0.2.2')
  await f.coordinator.check('browser', true)
  f.advance(1000)
  f.respond(async () => new Response('192.0.2.2'))
  await assert.rejects(f.coordinator.check('browser', true))
  assert.equal(f.coordinator.snapshot('browser').verified, false)
  await assert.rejects(f.coordinator.check('browser'))
  assert.throws(() => f.coordinator.status('browser'))
})

await test('a recovered exit with a month-long Retry-After does not enter a millisecond polling loop', async (t) => {
  const f = await fixture(t)
  f.observations.http = native()
  f.coordinator.start()
  await f.coordinator.tick()
  f.advance(60000)
  await f.coordinator.check('browser')
  f.advance(30000)
  f.respond(async () => new Response(null, { status: 429, headers: { 'Retry-After': '2678400' } }))
  await assert.rejects(f.coordinator.check('browser', true), { code: 'VPN_UNAVAILABLE' })
  assert.ok(f.coordinator.snapshot('browser').nextRetryAt! - f.now() > 2147483647)
  const observations = t.mock.method(f.options, 'observe')
  await wait(25)
  assert.equal(observations.mock.callCount(), 0)
})

await test('metadata Retry-After saturates safely and restores older oversized deadlines', async (t) => {
  const f = await fixture(t, true)
  let now = f.now()
  f.options.now = () => now++
  f.observations.browser = native()
  f.respond(
    async () =>
      new Response(null, {
        status: 429,
        headers: { 'Retry-After': String(Math.ceil(Number.MAX_SAFE_INTEGER / 1000)) },
      }),
  )
  await assert.rejects(f.coordinator.check('browser', true))
  const file = f.options.path + '.vpn-metadata'
  const state = JSON.parse(await readFile(file, 'utf8')) as { roles: { browser: { retryAt: number } } }
  assert.equal(state.roles.browser.retryAt, Number.MAX_SAFE_INTEGER)

  state.roles.browser.retryAt = Number.MAX_SAFE_INTEGER + 2
  await writeFile(file, JSON.stringify(state))
  const restarted = new VpnMetadataCoordinator(f.options)
  t.after(() => restarted.close())
  await restarted.load()
  await assert.rejects(
    restarted.check('browser', true),
    (error: unknown) => error instanceof WorkerError && error.retryAfterMs! > Number.MAX_SAFE_INTEGER - now - 1000,
  )
  assert.equal(f.calls.length, 1)
})
