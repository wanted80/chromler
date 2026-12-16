import assert from 'node:assert/strict'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { VpnRecovery } from '../vpn-recovery.ts'
import { recoveryDefaults } from '../operational-settings.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { WorkerError, VpnVerificationPending } from '../worker-policy.ts'

const settings = {
  ...recoveryDefaults,
  enabled: true,
  cycleTimeoutMs: 2000,
  tunnelSettleMs: 1,
  controlTimeoutMs: 1,
  reconnectTimeoutMs: 200,
  pollIntervalMs: 5,
  reselectionDelayMs: 5,
  backoffMs: 100,
}
const exit = (ip: string) => ({ ip, country: getBrowserProfileCountry('Netherlands')! })
async function statePath(t: TestContext) {
  const folder = await mkdtemp(join(tmpdir(), 'vpn-recovery-'))
  t.after(() => rm(folder, { recursive: true, force: true }))
  return join(folder, 'recovery.json')
}

await test('pending provider evidence is bounded by the reconnection timeout without changing the tunnel again', async (t) => {
  let starts = 0
  let verifications = 0
  const recovery = new VpnRecovery({ ...settings, reconnectTimeoutMs: 30 }, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      starts++
    },
    verify: async () => {
      verifications++
      throw new VpnVerificationPending('VPN_UNAVAILABLE', 'Provider IP pending')
    },
    recycled: async () => assert.fail('Unverified evidence must not start Chrome'),
  })
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(starts, 1)
  assert.ok(verifications > 1)
  assert.equal(recovery.snapshot().phase, 'backoff')
  assert.equal(recovery.snapshot().lastError, 'EXIT_VERIFICATION_FAILED')
  assert.equal(recovery.snapshot().tunnelPhase, 'active')
})

await test('slow exit verification receives the remaining reconnection budget', async (t) => {
  let verificationSignal: AbortSignal | undefined
  const recovery = new VpnRecovery({ ...settings, reconnectTimeoutMs: 30 }, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {},
    verify: async (signal) => {
      verificationSignal = signal
      await delay(1000, undefined, { signal })
      return exit('192.0.2.2')
    },
    recycled: async () => assert.fail('Late exit evidence must not start Chrome'),
  })
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(verificationSignal?.aborted, true)
  assert.equal(recovery.snapshot().lastError, 'EXIT_VERIFICATION_FAILED')
  assert.equal(recovery.snapshot().phase, 'backoff')
})

await test('concurrent recovery requests share one tunnel change and retain rejected origins after restart', async (t) => {
  const path = await statePath(t)
  let release!: () => void
  let started!: () => void
  const running = new Promise<void>((resolve) => {
    started = resolve
  })
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  let changes = 0
  let recycled = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
      started()
      await gate
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {
      recycled++
    },
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.load()
  const first = recovery.request('https://first.example', '192.0.2.1')
  await running
  const second = recovery.request('https://second.example', '192.0.2.1')
  await delay(10)
  assert.equal(changes, 1)
  release()
  await Promise.all([first, second])
  assert.equal(recycled, 1)
  assert.equal(recovery.snapshot().phase, 'idle')
  const restarted = new VpnRecovery({ ...settings, rejectedExitRetentionMs: 1 }, path, hooks)
  await restarted.load()
  assert.equal(restarted.rejected('https://first.example', '192.0.2.1'), true)
  assert.equal(restarted.rejected('https://second.example', '192.0.2.1'), true)
  assert.equal(restarted.rejected('https://first.example', '192.0.2.2'), false)
})

await test('an IP verification outage backs off and rechecks the same tunnel across restart', async (t) => {
  const path = await statePath(t)
  let changes = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => {
      throw new Error('Fixture lookup outage')
    },
    recycled: async () => {},
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(recovery.snapshot().lastError, 'EXIT_VERIFICATION_FAILED')
  const retryAt = recovery.snapshot().retryAt!
  const restarted = new VpnRecovery(settings, path, { ...hooks, verify: async () => exit('192.0.2.2') })
  await restarted.load()
  await restarted.resume()
  assert.equal(changes, 1)
  assert.equal(restarted.snapshot().retryAt, retryAt)
  const realNow = Date.now.bind(Date)
  const resumedAt = realNow()
  t.mock.method(Date, 'now', () => retryAt + 1 + realNow() - resumedAt)
  await restarted.resume()
  assert.equal(restarted.snapshot().phase, 'idle')
  assert.equal(changes, 1, 'a lookup outage must not repeatedly change a healthy tunnel')
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 1)
})

await test('repeated exits exhaust the configured budget and persist backoff without shortening it', async (t) => {
  const path = await statePath(t)
  let changes = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.1'),
    recycled: async () => {
      assert.fail('A rejected exit must not start Chrome')
    },
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(changes, 3)
  assert.equal(recovery.snapshot().lastError, 'RECOVERY_EXHAUSTED')
  const retryAt = recovery.snapshot().retryAt
  const restarted = new VpnRecovery({ ...settings, backoffMs: 1 }, path, hooks)
  await restarted.load()
  await restarted.resume()
  assert.equal(changes, 3)
  assert.equal(restarted.snapshot().retryAt, retryAt)
})

await test('the recovery cycle deadline aborts slow readiness checks', async () => {
  let readinessSignal: AbortSignal | undefined
  const recovery = new VpnRecovery({ ...settings, cycleTimeoutMs: 40, reconnectTimeoutMs: 30 }, undefined, {
    signal: new AbortController().signal,
    reconnect: async () => {},
    stop: async () => {},
    stopped: async () => true,
    healthy: async (signal) => {
      readinessSignal = signal
      await delay(1000, undefined, { signal })
      return false
    },
    verify: async () => {
      assert.fail('Unhealthy tunnels cannot be verified')
    },
    recycled: async () => {},
  })
  await recovery.request()
  assert.ok(readinessSignal?.aborted)
  assert.ok(readinessSignal.reason instanceof DOMException)
  assert.equal(readinessSignal.reason.name, 'TimeoutError')
  assert.equal(recovery.snapshot().phase, 'backoff')
  assert.equal(recovery.snapshot().running, false)
  assert.equal(recovery.snapshot().lastError, 'RECOVERY_FAILED')
})

await test('unreadable recovery state is preserved and fails closed', async (t) => {
  const path = await statePath(t)
  await writeFile(path, '{bad state')
  const recovery = new VpnRecovery(settings, path, {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      assert.fail('Invalid state cannot change a tunnel')
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  await assert.rejects(recovery.load(), /unreadable/)
  assert.equal(await readFile(path, 'utf8'), '{bad state')
})

await test('origin cycles persist until a successful crawl, then reset independently', async (t) => {
  const path = await statePath(t)
  let address = 1
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      address++
    },
    verify: async () => exit('192.0.2.' + address),
    recycled: async () => {},
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.request('https://site.example', '192.0.2.1')
  await recovery.request('https://site.example', '192.0.2.2')
  assert.equal(recovery.snapshot().origins['https://site.example']?.cycles, 2)
  const restarted = new VpnRecovery(settings, path, hooks)
  await restarted.load()
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 2)
  await restarted.recordSuccess(['https://other.example'])
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 2)
  await restarted.recordSuccess(['https://site.example'])
  await restarted.request('https://site.example', '192.0.2.3')
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 1)
})

await test('failed automatic cycles exhaust one origin without blocking another or resetting on restart', async (t) => {
  const path = await statePath(t)
  let changes = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.1'),
    recycled: async () => {},
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.request('https://site.example', '192.0.2.1')
  let now = recovery.snapshot().retryAt! + 1
  const realNow = Date.now.bind(Date)
  const resumedAt = realNow()
  t.mock.method(Date, 'now', () => now + realNow() - resumedAt)
  await recovery.resume()
  now = recovery.snapshot().retryAt! + 1
  await recovery.resume()
  assert.equal(changes, settings.maxReselections * settings.maxOriginRecoveryCycles)
  assert.equal(recovery.blocked, false)
  const failure = recovery.originFailure('https://site.example')!
  assert.equal(failure.code, 'SITE_VPN_RECOVERY_EXHAUSTED')
  assert.equal(failure.status, 503)
  assert.ok(failure.retryAfterMs! > settings.originFailureCooldownMs - 1000)
  await recovery.resume()
  await assert.rejects(
    recovery.request('https://site.example'),
    (error: unknown) => error instanceof WorkerError && error.code === failure.code,
  )
  assert.equal(changes, 9)
  const restarted = new VpnRecovery(
    { ...settings, originFailureCooldownMs: 1, maxOriginRecoveryCycles: 100 },
    path,
    hooks,
  )
  await restarted.load()
  assert.equal(
    restarted.snapshot().origins['https://site.example']?.retryAt,
    recovery.snapshot().origins['https://site.example']?.retryAt,
  )
  await restarted.recordSuccess(['https://site.example'])
  assert.ok(restarted.originFailure('https://site.example'), 'success must not clear an active stop')
  await restarted.request('https://other.example', '192.0.2.2')
  assert.equal(changes, 10)
  assert.equal(restarted.originFailure('https://other.example'), undefined)
  now += settings.originFailureCooldownMs + 1
  await restarted.request('https://site.example', '192.0.2.2')
  assert.equal(restarted.originFailure('https://site.example'), undefined)
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 1)
})

await test('a continued denial after the last changed exit stops before another cycle', async (t) => {
  let changes = 0
  const recovery = new VpnRecovery({ ...settings, maxOriginRecoveryCycles: 1 }, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(recovery.originFailure('https://site.example'), undefined, 'the new exit still gets a crawl attempt')
  await assert.rejects(
    recovery.recordDenial('https://site.example'),
    (error: unknown) => error instanceof WorkerError && error.code === 'SITE_VPN_RECOVERY_EXHAUSTED',
  )
  await assert.rejects(recovery.request('https://site.example', '192.0.2.2'))
  assert.equal(changes, 1)
})

await test('requests joining the same cycle consume one persisted origin cycle', async (t) => {
  const path = await statePath(t)
  let release!: () => void
  let started!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const entered = new Promise<void>((resolve) => {
    started = resolve
  })
  t.after(() => release())
  const recovery = new VpnRecovery({ ...settings, maxOriginRecoveryCycles: 1 }, path, {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      const stored = JSON.parse(await readFile(path, 'utf8')) as { originBudgets: Record<string, { cycles: number }> }
      assert.equal(
        stored.originBudgets['https://site.example']?.cycles,
        1,
        'reserve the cycle before changing the tunnel',
      )
      started()
      await gate
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  const first = recovery.request('https://site.example', '192.0.2.1')
  await entered
  const second = recovery.request('https://site.example', '192.0.2.1')
  release()
  await Promise.all([first, second])
  assert.equal(recovery.snapshot().origins['https://site.example']?.cycles, 1)
  assert.equal(recovery.originFailure('https://site.example'), undefined)
})

await test('incomplete or unsupported recovery state and malformed origin budgets fail without rewriting', async (t) => {
  const path = await statePath(t)
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {},
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  await recovery.request('https://site.example', '192.0.2.1')
  const stored = JSON.parse(await readFile(path, 'utf8')) as Record<string, unknown>
  for (const key of Object.keys(stored)) {
    const incomplete = { ...stored }
    delete incomplete[key]
    const serialized = JSON.stringify(incomplete)
    await writeFile(path, serialized)
    await assert.rejects(new VpnRecovery(settings, path, hooks).load())
    assert.equal(await readFile(path, 'utf8'), serialized)
  }
  for (const version of [1, 3]) {
    const unsupported = JSON.stringify({ ...stored, version })
    await writeFile(path, unsupported)
    await assert.rejects(new VpnRecovery(settings, path, hooks).load(), /Invalid recovery state/)
    assert.equal(await readFile(path, 'utf8'), unsupported)
  }
  for (const originBudgets of [null, [], { 'https://site.example': { cycles: -1, retryAt: 0 } }]) {
    const invalid = JSON.stringify({ ...stored, originBudgets })
    await writeFile(path, invalid)
    await assert.rejects(new VpnRecovery(settings, path, hooks).load(), /Invalid origin recovery budget/)
    assert.equal(await readFile(path, 'utf8'), invalid)
  }
})

await test('connection-only recovery does not charge origin budgets', async (t) => {
  let changes = 0
  const recovery = new VpnRecovery(settings, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  await recovery.request(undefined, '192.0.2.1')
  assert.equal(changes, 1)
  assert.deepEqual(recovery.snapshot().origins, {})
})

await test('connection-only recovery can restore the same independently verified exit without rotating it again', async (t) => {
  let changes = 0
  let restarts = 0
  const recovery = new VpnRecovery(settings, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.1'),
    recycled: async () => {
      restarts++
    },
  })
  await recovery.request(undefined, '192.0.2.1')
  assert.equal(changes, 1)
  assert.equal(restarts, 1)
  assert.equal(recovery.snapshot().phase, 'idle')
  assert.deepEqual(recovery.snapshot().origins, {})
})

await test('a website denial joining connection recovery still rejects the old exit', async (t) => {
  const path = await statePath(t)
  let release!: () => void
  let started!: () => void
  const gate = new Promise<void>((resolve) => {
    release = resolve
  })
  const entered = new Promise<void>((resolve) => {
    started = resolve
  })
  t.after(() => release())
  let changes = 0
  const accepted: string[] = []
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
      started()
      await gate
    },
    verify: async () => exit(changes === 1 ? '192.0.2.1' : '192.0.2.2'),
    recycled: async (value: { ip: string }) => {
      accepted.push(value.ip)
    },
  }
  const recovery = new VpnRecovery(settings, path, hooks)
  const connection = recovery.request(undefined, '192.0.2.1')
  await entered
  const website = recovery.request('https://site.example', '192.0.2.1')
  await delay(10)
  assert.equal(recovery.rejected('https://site.example', '192.0.2.1'), true)
  release()
  await Promise.all([connection, website])
  assert.equal(changes, 2)
  assert.deepEqual(accepted, ['192.0.2.2'])
  assert.equal(recovery.snapshot().origins['https://site.example']?.cycles, 1)
  const restarted = new VpnRecovery(settings, path, hooks)
  await restarted.load()
  assert.equal(restarted.rejected('https://site.example', '192.0.2.1'), true)
})

await test('failed origin-budget persistence prevents control operations and subsequent recovery', async (t) => {
  const path = await statePath(t)
  await mkdir(path)
  let changes = 0
  const recovery = new VpnRecovery(settings, path, {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  const unavailable = (error: unknown) => error instanceof WorkerError && error.code === 'STATE_UNAVAILABLE'
  await assert.rejects(recovery.request('https://site.example', '192.0.2.1'), unavailable)
  assert.equal(recovery.snapshot().stateFailed, true)
  await rm(path, { recursive: true })
  await assert.rejects(recovery.request('https://site.example', '192.0.2.1'), unavailable)
  await recovery.resume()
  assert.equal(changes, 0)
})

await test('restart resumes an interrupted cycle without resetting its origin or reselection budget', async (t) => {
  const path = await statePath(t)
  let changes = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    healthy: async () => true,
    reconnect: async () => {
      changes++
    },
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  }
  const first = new VpnRecovery(settings, path, hooks)
  await first.request('https://site.example', '192.0.2.1')
  const state = JSON.parse(await readFile(path, 'utf8')) as Record<string, unknown>
  const deadline = Date.now() + 1500
  await writeFile(
    path,
    JSON.stringify({
      ...state,
      phase: 'recovering',
      deadline,
      retryAt: 0,
      reselections: 2,
      needsReselection: true,
      previousIp: '192.0.2.1',
      origins: ['https://site.example'],
      countedOrigins: ['https://site.example'],
    }),
  )
  const restarted = new VpnRecovery({ ...settings, cycleTimeoutMs: 10000 }, path, {
    ...hooks,
    verify: async () => exit('192.0.2.1'),
  })
  await restarted.load()
  await restarted.resume()
  assert.equal(changes, 2, 'only the remaining one of three reselections is available after restart')
  assert.equal(restarted.snapshot().deadline, deadline)
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 1)
  assert.equal(restarted.snapshot().lastError, 'RECOVERY_EXHAUSTED')
})

await test('confirmed shutdown precedes a persisted quiet interval and authenticated tunnel start', async (t) => {
  const path = await statePath(t)
  const events: string[] = []
  let stopped = false
  let shutdownAt = 0
  const recovery = new VpnRecovery({ ...settings, tunnelSettleMs: 40 }, path, {
    signal: new AbortController().signal,
    stop: async () => {
      events.push('stop')
      shutdownAt = Date.now()
      stopped = true
    },
    stopped: async () => stopped,
    reconnect: async () => {
      const state = JSON.parse(await readFile(path, 'utf8')) as { tunnelPhase: string; startNotBefore: number }
      assert.equal(state.tunnelPhase, 'starting')
      assert.ok(Date.now() >= state.startNotBefore)
      assert.ok(Date.now() - shutdownAt >= 40)
      events.push('start')
      stopped = false
    },
    healthy: async () => {
      events.push('health')
      return true
    },
    verify: async () => {
      events.push('verify')
      return exit('192.0.2.2')
    },
    recycled: async () => {
      events.push('browser')
    },
  })
  await recovery.request('https://site.example', '192.0.2.1')
  assert.deepEqual(events, ['stop', 'start', 'health', 'verify', 'browser'])
  assert.equal(recovery.snapshot().phase, 'idle')
  assert.equal(recovery.snapshot().startNotBefore, null)
})

await test('worker interruption and shorter configuration cannot erase an unfinished quiet interval', async (t) => {
  const path = await statePath(t)
  const shutdown = new AbortController()
  let stops = 0
  let starts = 0
  const hooks = {
    stop: async () => {
      stops++
    },
    stopped: async () => true,
    reconnect: async () => {
      starts++
    },
    healthy: async () => true,
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  }
  const first = new VpnRecovery({ ...settings, tunnelSettleMs: 150, backoffMs: 1 }, path, {
    ...hooks,
    signal: shutdown.signal,
    stopped: async () => {
      if (first.snapshot().tunnelPhase === 'settling') shutdown.abort()
      return true
    },
  })
  await first.request('https://site.example', '192.0.2.1')
  const startNotBefore = first.snapshot().startNotBefore!
  assert.ok(startNotBefore > Date.now())
  assert.equal(starts, 0)
  const restarted = new VpnRecovery({ ...settings, tunnelSettleMs: 1, backoffMs: 1 }, path, {
    ...hooks,
    signal: new AbortController().signal,
    reconnect: async () => {
      assert.ok(Date.now() >= startNotBefore, 'the saved quiet interval must finish before starting')
      starts++
    },
  })
  await restarted.load()
  assert.equal(restarted.snapshot().startNotBefore, startNotBefore)
  await delay(5)
  await restarted.resume()
  assert.equal(stops, 1, 'resume a confirmed stop without stopping or shortening its interval')
  assert.equal(starts, 1)
  assert.equal(restarted.snapshot().origins['https://site.example']?.cycles, 1)
  assert.equal(restarted.snapshot().phase, 'idle')
})

await test('an unexpected tunnel start resets the quiet interval and consumes the remaining reselection budget', async (t) => {
  let stopped = false
  let stops = 0
  let startedAt = 0
  let lastStop = 0
  const recovery = new VpnRecovery({ ...settings, tunnelSettleMs: 30 }, await statePath(t), {
    signal: new AbortController().signal,
    stop: async () => {
      stops++
      lastStop = Date.now()
      stopped = true
    },
    stopped: async () => {
      if (recovery.snapshot().tunnelPhase === 'settling' && stops === 1) stopped = false
      return stopped
    },
    reconnect: async () => {
      startedAt = Date.now()
      stopped = false
    },
    healthy: async () => true,
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  })
  await recovery.request()
  assert.equal(stops, 2)
  assert.equal(recovery.snapshot().reselections, 2)
  assert.ok(startedAt - lastStop >= 30)
  assert.equal(recovery.snapshot().phase, 'idle')
})

await test('failed or unconfirmed shutdown never starts or verifies another tunnel', async (t) => {
  for (const failure of ['stop', 'confirmation'] as const) {
    const recovery = new VpnRecovery(settings, await statePath(t), {
      signal: new AbortController().signal,
      stop: async () => {
        if (failure === 'stop') throw new Error('Fixture control failure')
      },
      stopped: async () => false,
      reconnect: async () => assert.fail('Cannot start without confirmed shutdown'),
      healthy: async () => assert.fail('Cannot probe without safe reconnection'),
      verify: async () => assert.fail('Cannot verify without safe reconnection'),
      recycled: async () => assert.fail('Cannot restart Chrome without safe reconnection'),
    })
    await recovery.request()
    assert.equal(recovery.snapshot().phase, 'backoff')
    assert.equal(recovery.snapshot().tunnelPhase, 'stopping')
  }
})

await test('a fresh connection recovery fits the minimum configured cycle with persisted state', async (t) => {
  let starts = 0
  const path = await statePath(t)
  const realNow = Date.now.bind(Date)
  let last = realNow()
  // Guarantee that admission and the subsequent persisted-state check occur at different times.
  t.mock.method(Date, 'now', () => (last = Math.max(last + 1, realNow())))
  const recovery = new VpnRecovery(
    { ...settings, reconnectTimeoutMs: 200, pollIntervalMs: 200, cycleTimeoutMs: 203 },
    path,
    {
      signal: new AbortController().signal,
      healthy: async () => true,
      stop: async () => {},
      stopped: async () => true,
      reconnect: async () => {
        starts++
      },
      verify: async () => exit('192.0.2.1'),
      recycled: async () => {},
    },
  )
  await recovery.request()
  assert.equal(starts, 1)
  assert.equal(recovery.snapshot().phase, 'idle')
})

await test('an insufficient cycle budget backs off before stopping another tunnel', async (t) => {
  let stops = 0
  let starts = 0
  const recovery = new VpnRecovery(
    { ...settings, cycleTimeoutMs: 100, reconnectTimeoutMs: 20, tunnelSettleMs: 70, reselectionDelayMs: 1 },
    await statePath(t),
    {
      signal: new AbortController().signal,
      stop: async () => {
        stops++
      },
      stopped: async () => true,
      reconnect: async () => {
        starts++
      },
      healthy: async () => true,
      verify: async () => exit('192.0.2.1'),
      recycled: async () => assert.fail('Rejected exits cannot start Chrome'),
    },
  )
  await recovery.request('https://site.example', '192.0.2.1')
  assert.equal(stops, 1)
  assert.equal(starts, 1)
  assert.equal(recovery.snapshot().tunnelPhase, 'active')
  assert.equal(recovery.snapshot().lastError, 'RECOVERY_EXHAUSTED')
})

await test('an interrupted start that reached Gluetun resumes verification without another connection', async (t) => {
  const path = await statePath(t)
  let stopped = false
  let stops = 0
  let starts = 0
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {
      stops++
      stopped = true
    },
    stopped: async () => stopped,
    reconnect: async () => {
      starts++
      stopped = false
      throw new Error('Fixture lost start response after connection started')
    },
    healthy: async () => true,
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  }
  const first = new VpnRecovery({ ...settings, backoffMs: 1 }, path, hooks)
  await first.request()
  assert.equal(first.snapshot().tunnelPhase, 'starting')
  const restarted = new VpnRecovery(settings, path, hooks)
  await restarted.load()
  await delay(5)
  await restarted.resume()
  assert.equal(stops, 1)
  assert.equal(starts, 1)
  assert.equal(restarted.snapshot().phase, 'idle')
})

await test('malformed persisted settlement state fails closed without modifying the file', async (t) => {
  const path = await statePath(t)
  const hooks = {
    signal: new AbortController().signal,
    stop: async () => {},
    stopped: async () => true,
    reconnect: async () => {},
    healthy: async () => true,
    verify: async () => exit('192.0.2.2'),
    recycled: async () => {},
  }
  await new VpnRecovery(settings, path, hooks).request()
  const state = JSON.parse(await readFile(path, 'utf8')) as Record<string, unknown>
  for (const fields of [
    { startNotBefore: -1 },
    { startNotBefore: 123 },
    { startNotBefore: null },
    { settleMs: '240000' },
    { settleMs: null },
    { tunnelPhase: 'unknown' },
    { tunnelPhase: null },
    { tunnelPhase: 'settling', startNotBefore: 0, settleMs: 10 },
    { phase: 'recovering', tunnelPhase: 'stopping', settleMs: 0 },
  ]) {
    const source = JSON.stringify({ ...state, ...fields })
    await writeFile(path, source)
    await assert.rejects(new VpnRecovery(settings, path, hooks).load(), /Invalid tunnel settlement state/)
    assert.equal(await readFile(path, 'utf8'), source)
  }
})
