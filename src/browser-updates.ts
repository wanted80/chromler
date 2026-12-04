import { execFile } from 'node:child_process'
import { createWriteStream } from 'node:fs'
import { mkdir, readFile, rename, rm, access, readdir } from 'node:fs/promises'
import { dirname, join } from 'node:path'
import { Readable } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import { promisify } from 'node:util'
import { writeAtomic } from './atomic-state.ts'
import { type UpdateSettings, requestDefaults } from './operational-settings.ts'
import { CrawlHttpError } from './navigation.ts'
import { SitePolicy, WorkerError } from './worker-policy.ts'

const run = promisify(execFile)
type Installation = { version: string; executablePath: string }
type BrowserState = {
  version: 1
  active: Installation
  previous: Installation | null
  staged: Installation | null
  lastWindow: string | null
}

export function activationWindow(settings: UpdateSettings, now = new Date()): string | null {
  const parts = Object.fromEntries(
    new Intl.DateTimeFormat('en-GB', {
      timeZone: settings.timezone,
      weekday: 'short',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hourCycle: 'h23',
    })
      .formatToParts(now)
      .map((part) => [part.type, part.value]),
  )
  const weekday = ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'].indexOf(parts.weekday) + 1
  if (weekday !== settings.weekday || weekday > 5) return null
  const [hours, minutes] = settings.time.split(':').map(Number)
  const elapsed =
    ((Number(parts.hour) - hours) * 3600 + (Number(parts.minute) - minutes) * 60 + Number(parts.second)) * 1000
  return elapsed >= 0 && elapsed < settings.windowMs ? `${parts.year}-${parts.month}-${parts.day}` : null
}

export class BrowserUpdates {
  private state: BrowserState
  private phase = 'idle'
  private lastError: string | null = null
  private controller?: AbortController
  private pending?: Promise<unknown>
  private timer?: ReturnType<typeof setInterval>
  private readonly policy: SitePolicy

  constructor(
    private readonly settings: UpdateSettings,
    private readonly imageExecutablePath: string,
    private readonly hooks: {
      verify: (signal: AbortSignal) => Promise<unknown>
      busy: () => boolean
      recovering: () => boolean
      maintenance: <T>(
        action: (signal: AbortSignal) => Promise<T>,
        timeoutMs: number,
        signal: AbortSignal,
      ) => Promise<T>
      compatibility: (installation: Installation, signal: AbortSignal) => Promise<void>
      activate: (installation: Installation, signal: AbortSignal) => Promise<void>
    },
    private readonly root = '/app/browsers',
    rateLimitCooldownMs = requestDefaults.rateLimitCooldownMs,
  ) {
    this.state = {
      version: 1,
      active: { version: 'image', executablePath: imageExecutablePath },
      previous: null,
      staged: null,
      lastWindow: null,
    }
    this.policy = new SitePolicy(join(root, 'download-policy.json'), 0, rateLimitCooldownMs)
  }

  async load(): Promise<void> {
    await mkdir(this.root, { recursive: true, mode: 0o700 })
    await this.policy.load()
    let data: unknown
    try {
      data = JSON.parse(await readFile(join(this.root, 'manifest.json'), 'utf8')) as unknown
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') return
      throw new Error('Browser manifest is unreadable', { cause: error })
    }
    const state = data as BrowserState
    const valid = (value: Installation | null) =>
      value &&
      typeof value.version === 'string' &&
      typeof value.executablePath === 'string' &&
      ((value.version === 'image' && value.executablePath.startsWith('/')) ||
        (/^\d+\.\d+\.\d+\.\d+$/.test(value.version) &&
          value.executablePath.startsWith(this.root + '/installations/' + value.version + '/') &&
          !value.executablePath.includes('..')))
    if (
      !state ||
      state.version !== 1 ||
      !valid(state.active) ||
      (state.previous !== null && !valid(state.previous)) ||
      (state.staged !== null && !valid(state.staged)) ||
      !(state.lastWindow === null || typeof state.lastWindow === 'string')
    )
      throw new Error('Invalid browser manifest; refusing to change the active browser')
    // The image slot follows the configured binary across image/config changes.
    for (const slot of [state.active, state.previous, state.staged]) {
      if (slot?.version === 'image') slot.executablePath = this.imageExecutablePath
    }
    await access(state.active.executablePath)
    this.state = state
  }

  get executablePath(): string {
    return this.state.active.executablePath
  }
  snapshot() {
    return {
      ...this.state,
      enabled: this.settings.enabled,
      automatic: this.settings.automatic,
      phase: this.phase,
      lastError: this.lastError,
    }
  }

  start(): void {
    if (!this.settings.enabled || !this.settings.automatic) return
    this.timer = setInterval(() => {
      void this.scheduled().catch(() => {
        this.lastError = 'AUTOMATIC_UPDATE_FAILED'
      })
    }, this.settings.pollIntervalMs)
    this.timer.unref()
  }

  async interrupt(): Promise<void> {
    this.controller?.abort(new WorkerError('VPN_RECOVERING', 'Browser update interrupted for VPN recovery'))
    await this.pending?.catch(() => undefined)
  }

  async close(): Promise<void> {
    clearInterval(this.timer)
    await this.interrupt()
  }

  private async scheduled(): Promise<void> {
    const window = activationWindow(this.settings)
    if (!window || this.state.lastWindow === window || this.pending) return
    this.state.lastWindow = window
    await this.save()
    // Never catch up after missed or busy windows; even DST fallback cannot repeat a date.
    if (this.hooks.busy() || this.hooks.recovering()) {
      this.lastError = 'BUSY_WINDOW_SKIPPED'
      return
    }
    await this.update(false, false)
  }

  async update(downloadOnly = false, outsideWindow = false, external?: AbortSignal): Promise<unknown> {
    return this.exclusive(async (signal) => {
      if (!downloadOnly && !outsideWindow && !activationWindow(this.settings))
        throw new WorkerError(
          'OUTSIDE_MAINTENANCE_WINDOW',
          'Use --outside-window to explicitly activate outside the configured window',
          409,
        )
      const candidate = await this.download(signal)
      if (!downloadOnly) {
        if (!outsideWindow && (!activationWindow(this.settings) || this.hooks.busy()))
          throw new WorkerError('BUSY_WINDOW_SKIPPED', 'Candidate staged; activation window is busy or has ended', 409)
        await this.activate(candidate, signal)
      }
      this.phase = 'idle'
      return this.snapshot()
    }, external)
  }

  async rollback(outsideWindow = false, external?: AbortSignal): Promise<unknown> {
    return this.exclusive(async (signal) => {
      if (!outsideWindow && !activationWindow(this.settings))
        throw new WorkerError(
          'OUTSIDE_MAINTENANCE_WINDOW',
          'Use --outside-window to explicitly roll back outside the configured window',
          409,
        )
      if (!this.state.previous)
        throw new WorkerError('NO_PREVIOUS_BROWSER', 'No previous browser installation is retained', 409)
      await this.activate(this.state.previous, signal)
      this.phase = 'idle'
      return this.snapshot()
    }, external)
  }

  private async exclusive(action: (signal: AbortSignal) => Promise<unknown>, external?: AbortSignal): Promise<unknown> {
    if (!this.settings.enabled)
      throw new WorkerError('BROWSER_UPDATES_DISABLED', 'Enable chromler.browserUpdates.enabled first', 409)
    if (this.pending || this.hooks.recovering())
      throw new WorkerError('MAINTENANCE_BUSY', 'Browser coordinator is busy', 409)
    external?.throwIfAborted()
    this.controller = new AbortController()
    const signal = AbortSignal.any([this.controller.signal, ...(external ? [external] : [])])
    this.lastError = null
    this.pending = action(signal)
    try {
      return await this.pending
    } catch (error) {
      const failure: unknown = signal.aborted ? signal.reason : error
      this.lastError ??= failure instanceof WorkerError ? failure.code : 'BROWSER_UPDATE_FAILED'
      throw failure instanceof WorkerError
        ? failure
        : new WorkerError('BROWSER_UPDATE_FAILED', 'Browser update failed; the working installation is retained')
    } finally {
      this.phase = 'idle'
      this.pending = undefined
      this.controller = undefined
    }
  }

  private async read(url: string, signal: AbortSignal): Promise<Response> {
    const origin = new URL(url).origin
    this.policy.assertAvailable(origin)
    const response = await fetch(url, { signal, redirect: 'manual' })
    if (!response.ok || response.headers.get('cf-mitigated') === 'challenge') {
      const error = new CrawlHttpError({
        status: () => response.status,
        statusText: () => response.statusText,
        headers: () => Object.fromEntries(response.headers),
        url: () => url,
      })
      try {
        await this.policy.record(origin, error)
      } finally {
        await response.body?.cancel().catch(() => undefined)
      }
      throw new WorkerError(
        'BROWSER_DOWNLOAD_FAILED',
        'Chrome download service did not return successful content',
        502,
        error.retryAfterMs,
      )
    }
    return response
  }

  private async download(external: AbortSignal): Promise<Installation> {
    this.phase = 'downloading'
    const signal = AbortSignal.any([external, AbortSignal.timeout(this.settings.downloadTimeoutMs)])
    await this.hooks.verify(signal)
    signal.throwIfAborted()
    const response = await this.read(
      'https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json',
      signal,
    )
    const manifest = (await response.json()) as {
      channels?: { Stable?: { version?: string; downloads?: { chrome?: { platform: string; url: string }[] } } }
    }
    const stable = manifest.channels?.Stable
    const version = stable?.version
    const platform = process.arch === 'x64' ? 'linux64' : process.arch === 'arm64' ? 'linux-arm64' : ''
    const url = stable?.downloads?.chrome?.find((item) => item.platform === platform)?.url
    if (
      !version ||
      !/^\d+\.\d+\.\d+\.\d+$/.test(version) ||
      !url ||
      !url.startsWith(`https://storage.googleapis.com/chrome-for-testing-public/${version}/${platform}/`)
    )
      throw new WorkerError(
        'BROWSER_UNSUPPORTED',
        'Stable Chrome for Testing has no supported build for this container',
        409,
      )
    if (this.state.active.version === version) return this.state.active
    if (this.state.staged?.version === version) return this.state.staged
    const destination = join(this.root, 'installations', version)
    const stage = join(this.root, 'staging')
    await rm(stage, { recursive: true, force: true })
    await mkdir(stage, { recursive: true, mode: 0o700 })
    const archive = join(stage, 'chrome.zip')
    try {
      const download = await this.read(url, signal)
      if (!download.body) throw new Error('Chrome archive is empty')
      await pipeline(Readable.fromWeb(download.body), createWriteStream(archive, { mode: 0o600 }), { signal })
      const listing = await run('unzip', ['-Z1', archive], { signal, maxBuffer: 4 * 1024 * 1024 })
      if (listing.stdout.split('\n').some((name) => name.startsWith('/') || name.split('/').includes('..')))
        throw new Error('Invalid Chrome archive paths')
      await run('unzip', ['-q', archive, '-d', stage], { signal })
      await rm(archive)
      signal.throwIfAborted()
      await mkdir(dirname(destination), { recursive: true, mode: 0o700 })
      // Reuse a retained previous version, otherwise commit the completed staged directory.
      try {
        await access(destination)
      } catch {
        await rename(stage, destination)
      }
      const candidate = { version, executablePath: join(destination, `chrome-${platform}`, 'chrome') }
      await access(candidate.executablePath)
      this.state.staged = candidate
      await this.save()
      return candidate
    } finally {
      await rm(stage, { recursive: true, force: true })
    }
  }

  private async activate(candidate: Installation, external: AbortSignal): Promise<void> {
    if (candidate.executablePath === this.state.active.executablePath) return
    this.phase = 'draining'
    await this.hooks.maintenance(
      async (signal) => {
        const previous = this.state.active
        const oldState = { ...this.state }
        try {
          this.phase = 'checking'
          await this.hooks.compatibility(
            candidate,
            AbortSignal.any([signal, AbortSignal.timeout(this.settings.compatibilityTimeoutMs)]),
          )
          signal.throwIfAborted()
          this.phase = 'activating'
          await this.hooks.activate(candidate, signal)
          signal.throwIfAborted()
          this.state.active = candidate
          this.state.previous = previous
          this.state.staged = null
          await this.save()
        } catch (error) {
          this.phase = 'rolling-back'
          this.state = oldState
          // Rollback has its own cleanup budget even if activation was cancelled.
          try {
            await this.hooks.activate(previous, AbortSignal.timeout(this.settings.rollbackTimeoutMs))
          } catch {
            // The selected executable and manifest still point to the working installation.
            // Readiness will recreate it when the VPN/browser becomes available again.
            this.lastError = 'BROWSER_ROLLBACK_PENDING'
          } finally {
            await this.save()
          }
          throw error
        }
      },
      this.settings.interruptionMs - this.settings.rollbackTimeoutMs,
      external,
    )
    await this.prune().catch(() => {
      this.lastError = 'BROWSER_CLEANUP_FAILED'
    })
  }

  private async prune(): Promise<void> {
    const retained = new Set([this.state.active, this.state.previous, this.state.staged].map((item) => item?.version))
    for (const name of await readdir(join(this.root, 'installations'))) {
      if (/^\d+\.\d+\.\d+\.\d+$/.test(name) && !retained.has(name))
        await rm(join(this.root, 'installations', name), { recursive: true, force: true })
    }
  }

  private async save(): Promise<void> {
    await writeAtomic(join(this.root, 'manifest.json'), this.state)
  }
}
