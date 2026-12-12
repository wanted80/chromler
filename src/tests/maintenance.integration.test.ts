import assert from 'node:assert/strict'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { setTimeout as delay } from 'node:timers/promises'
import { test, type TestContext } from 'node:test'
import { BrowserUpdates } from '../browser-updates.ts'
import { createWorker, type WorkerOptions } from '../worker.ts'
import { DEFAULT_BROWSER_FINGERPRINT_PROFILE, type CrawlResult } from '../chromler.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { recoveryDefaults, updateDefaults } from '../operational-settings.ts'
import { WorkerError } from '../worker-policy.ts'
import { abortable } from '../deadline.ts'

const version = '154.0.1.2'
const origin = 'https://maintenance.example'
const exit = { ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }
function gate() {
  let release!: () => void
  const promise = new Promise<void>((resolve) => {
    release = resolve
  })
  return { promise, release }
}
async function until(condition: () => boolean) {
  for (let i = 0; i < 200; i++) {
    if (condition()) return
    await delay(5)
  }
  assert.fail('Coordinator did not reach the expected state')
}
async function fixture(t: TestContext, overrides: Partial<WorkerOptions> = {}) {
  const root = await mkdtemp(join(tmpdir(), 'maintenance-'))
  const image = join(root, 'image-chrome')
  const directory = join(
    root,
    'installations',
    version,
    process.arch === 'arm64' ? 'chrome-linux-arm64' : 'chrome-linux64',
  )
  const candidate = join(directory, 'chrome')
  await mkdir(directory, { recursive: true })
  await writeFile(image, 'fixture')
  await writeFile(candidate, 'fixture', { mode: 0o700 })
  await writeFile(
    join(root, 'manifest.json'),
    JSON.stringify({
      version: 1,
      active: { version: 'image', executablePath: image },
      previous: null,
      staged: { version, executablePath: candidate },
      lastWindow: null,
    }),
  )
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json({
      channels: {
        Stable: {
          version,
          downloads: {
            chrome: [
              {
                platform: process.arch === 'arm64' ? 'linux-arm64' : 'linux64',
                url: `https://storage.googleapis.com/chrome-for-testing-public/${version}/${process.arch === 'arm64' ? 'linux-arm64' : 'linux64'}/chrome.zip`,
              },
            ],
          },
        },
      },
    }),
  )
  let selected = image
  let crawls = 0
  let closes = 0
  let failActivation = false
  let failRollback = false
  let compatibility: (signal: AbortSignal) => Promise<void> = async () => {}
  let crawl: (signal: AbortSignal) => Promise<void> = async () => {}
  const settings = {
    ...updateDefaults,
    interruptionMs: 500,
    drainTimeoutMs: 100,
    compatibilityTimeoutMs: 200,
    rollbackTimeoutMs: 100,
    pollIntervalMs: 10,
  }
  const worker = await createWorker({
    checkVpn: async () => exit,
    minIntervalMs: 0,
    schedulerIntervalMs: 5,
    queueTimeoutMs: 20,
    crawlDeadlineMs: 2000,
    onRecovery: () => updates.interrupt(),
    createSession: async () => {
      if (selected === candidate && failActivation) throw new Error('Candidate failed')
      if (selected === image && failRollback) throw new Error('Rollback failed')
      let connected = true
      return {
        connected: () => connected,
        close: async () => {
          connected = false
          closes++
        },
        crawl: async (url, options) => {
          crawls++
          await crawl(options!.signal!)
          return {
            content: '<main>Fixture</main>',
            targetUrl: url,
            finalUrl: url,
            status: 200,
            browserFingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
            browserRuntimeInfo: { name: 'fixture', version: '1', versionString: 'fixture/1', executablePath: selected },
          } satisfies CrawlResult
        },
      }
    },
    ...overrides,
  })
  const hooks: ConstructorParameters<typeof BrowserUpdates>[2] = {
    verify: (signal) => worker.verify(signal),
    busy: () => worker.isBusy(),
    recovering: () => worker.isRecovering(),
    maintenance: (action, timeout, signal) => worker.runMaintenance(action, timeout, signal, settings.drainTimeoutMs),
    compatibility: async (_installation, signal) => {
      await worker.recycle()
      await compatibility(signal)
    },
    activate: async (installation, signal) => {
      selected = installation.executablePath
      await worker.activateBrowser(signal)
    },
  }
  const updates = new BrowserUpdates(settings, image, hooks, root)
  await updates.load()
  await until(() => worker.browserStatus().ready)
  t.after(async () => {
    await updates.close()
    await worker.close()
    await rm(root, { recursive: true, force: true })
  })
  return {
    worker,
    updates,
    root,
    image,
    candidate,
    settings,
    hooks,
    crawls: () => crawls,
    closes: () => closes,
    selected: () => selected,
    setCrawl: (action: typeof crawl) => {
      crawl = action
    },
    setCompatibility: (action: typeof compatibility) => {
      compatibility = action
    },
    failLaunches: () => {
      failActivation = true
      failRollback = true
    },
    restoreLaunches: () => {
      failActivation = false
      failRollback = false
    },
    submit: (path: string) =>
      worker.submit(
        { url: origin + path, allowedOrigins: new Set([origin]), extraBlockStatuses: new Set(), timeoutMs: 1000 },
        new AbortController().signal,
      ),
  }
}

await test('the worker drains an active crawl and parks accepted jobs throughout activation', async (t) => {
  const f = await fixture(t)
  const active = gate()
  const checking = gate()
  t.after(() => {
    active.release()
    checking.release()
  })
  f.setCrawl((signal) => abortable(active.promise, signal))
  f.setCompatibility((signal) => abortable(checking.promise, signal))
  const first = f.submit('/active')
  await until(() => f.crawls() === 1)
  const update = f.updates.update(false, true)
  await until(() => f.updates.snapshot().phase === 'draining')
  const second = f.submit('/queued')
  active.release()
  await first
  await until(() => f.updates.snapshot().phase === 'checking')
  await delay(50)
  assert.equal(f.worker.browserStatus().ready, false)
  assert.equal(f.crawls(), 1)
  checking.release()
  await update
  assert.equal((await second).status, 200)
  assert.equal(f.selected(), f.candidate)
  assert.equal(f.crawls(), 2)
  assert.ok(f.closes() >= 1)
})

await test('drain timeout releases queued jobs without replacing the active browser', async (t) => {
  const f = await fixture(t)
  const active = gate()
  t.after(() => active.release())
  f.setCrawl((signal) => abortable(active.promise, signal))
  const first = f.submit('/active')
  await until(() => f.crawls() === 1)
  const update = assert.rejects(f.updates.update(false, true), /working installation is retained/)
  await until(() => f.updates.snapshot().phase === 'draining')
  const second = f.submit('/queued')
  await update
  assert.equal(f.selected(), f.image)
  assert.equal(f.closes(), 0)
  active.release()
  await Promise.all([first, second])
})

await test('recovery interrupts the updater while it drains the recovery-owning crawl without deadlock', async (t) => {
  let ip = exit.ip
  let changes = 0
  const f = await fixture(t, {
    vpnRotation: {
      ...recoveryDefaults,
      enabled: true,
      tunnelSettleMs: 1,
      controlTimeoutMs: 1,
      cycleTimeoutMs: 1000,
      reconnectTimeoutMs: 100,
      pollIntervalMs: 5,
    },
    checkVpn: async () => ({ ...exit, ip }),
    stopTunnel: async () => {},
    tunnelStopped: async () => true,
    tunnelHealthy: async () => true,
    reconnect: async () => {
      changes++
      ip = '192.0.2.2'
    },
  })
  const active = gate()
  t.after(() => active.release())
  f.setCrawl(async (signal) => {
    await abortable(active.promise, signal)
    f.setCrawl(async () => {})
    throw new WorkerError('VPN_UNAVAILABLE', 'Fixture unhealthy tunnel', 503, null, true)
  })
  const first = f.submit('/active')
  await until(() => f.crawls() === 1)
  const update = assert.rejects(
    f.updates.update(false, true),
    (error) => error instanceof WorkerError && error.code === 'VPN_RECOVERING',
  )
  await until(() => f.updates.snapshot().phase === 'draining')
  active.release()
  await update
  await first
  assert.equal(changes, 1)
  assert.equal(f.selected(), f.image)
  assert.equal(f.worker.browserStatus().ready, true)
})

await test('failed candidate and rollback launches retain the saved selection until readiness recovers', async (t) => {
  const f = await fixture(t)
  f.failLaunches()
  await assert.rejects(f.updates.update(false, true))
  assert.equal(f.updates.snapshot().lastError, 'BROWSER_ROLLBACK_PENDING')
  assert.equal(f.selected(), f.image)
  assert.equal(f.worker.browserStatus().ready, false)
  const saved = JSON.parse(await readFile(join(f.root, 'manifest.json'), 'utf8')) as {
    active: { executablePath: string }
  }
  assert.equal(saved.active.executablePath, f.image)
  f.restoreLaunches()
  await f.worker.activateBrowser(new AbortController().signal)
  assert.equal((await f.submit('/restored')).status, 200)
})

await test('shutdown aborts active maintenance, rejects queued jobs and closes the browser', async (t) => {
  const f = await fixture(t)
  f.setCompatibility(async (signal) => {
    await delay(10000, undefined, { signal })
  })
  const update = assert.rejects(f.updates.update(false, true))
  await until(() => f.updates.snapshot().phase === 'checking')
  const queued = assert.rejects(f.submit('/queued'))
  await f.worker.close()
  await Promise.all([update, queued])
  assert.equal(f.worker.browserStatus().ready, false)
  assert.equal(f.updates.snapshot().phase, 'idle')
  assert.ok(f.closes() >= 1)
})

await test('the automatic scheduler skips busy and missed windows, persists dates and handles timezone/DST changes', async (t) => {
  const f = await fixture(t)
  t.mock.timers.enable({ apis: ['Date', 'setInterval'], now: new Date('2026-10-15T05:00:00Z') })
  let busy = true
  const { settings } = f
  const hooks = { ...f.hooks, busy: () => busy }
  const automatic = new BrowserUpdates(settings, f.image, hooks, f.root)
  await automatic.load()
  automatic.start()
  t.after(() => automatic.close())
  t.mock.timers.tick(10)
  await until(() => automatic.snapshot().lastError === 'BUSY_WINDOW_SKIPPED')
  busy = false
  await automatic.close()
  const restarted = new BrowserUpdates(settings, f.image, hooks, f.root)
  await restarted.load()
  restarted.start()
  t.after(() => restarted.close())
  t.mock.timers.tick(10)
  await delay(20)
  assert.equal(restarted.snapshot().active.version, 'image', 'do not retry a busy date after restart')
  await restarted.close()
  t.mock.timers.setTime(new Date('2026-10-22T05:15:01Z').getTime())
  restarted.start()
  t.mock.timers.tick(10)
  await delay(20)
  assert.equal(restarted.snapshot().lastWindow, '2026-10-15', 'missed windows are not caught up')
  await restarted.close()
  t.mock.timers.setTime(new Date('2026-10-24T05:00:00Z').getTime())
  restarted.start()
  t.mock.timers.tick(10)
  await delay(20)
  assert.equal(restarted.snapshot().active.version, 'image', 'no weekend activation')
  await restarted.close()
  t.mock.timers.setTime(new Date('2026-10-29T06:00:00Z').getTime())
  restarted.start()
  t.mock.timers.tick(10)
  await until(() => restarted.snapshot().active.version === version && restarted.snapshot().phase === 'idle')
  await restarted.close()
  const changedZone = new BrowserUpdates({ ...settings, timezone: 'UTC' }, f.image, hooks, f.root)
  await changedZone.load()
  t.after(() => changedZone.close())
  t.mock.timers.setTime(new Date('2026-10-29T07:00:00Z').getTime())
  changedZone.start()
  t.mock.timers.tick(10)
  await delay(20)
  assert.equal(changedZone.snapshot().lastWindow, '2026-10-29')
  assert.equal(changedZone.snapshot().previous?.version, 'image', 'one activation per saved local date')
})
