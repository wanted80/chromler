import { type BrowserRuntimeInfo } from './chromler.ts'
import { type HTTPResponse, type Page } from 'puppeteer'

export const MAX_SNAPSHOT_BYTES = 64 * 1024

/** Retain only the origin: paths, queries, fragments and userinfo may contain credentials. */
export function sanitizedUrl(value: string): string {
  try {
    const url = new URL(value)
    return ['http:', 'https:'].includes(url.protocol) ? url.origin.slice(0, 256) + '/…' : '[redacted]'
  } catch {
    return '[invalid URL]'
  }
}

export function boundedSnapshot(value: unknown): string {
  const json = JSON.stringify(value)
  if (Buffer.byteLength(json) <= MAX_SNAPSHOT_BYTES) return json
  return JSON.stringify({
    truncated: true,
    message: 'Snapshot exceeded 64 KiB; reduce configured origins or inspect a later snapshot.',
  })
}

type Outcome = { code: string; upstreamStatus?: number; cfRay?: string; phase?: string; elapsedMs?: number }

type Observation = {
  url: string
  phase: string
  attachedAt: number
  timingsMs: Record<string, number>
  resources: { requested: number; responses: number; failed: number; pageErrors: number; httpErrors: number }
  response?: { status: number; url: string }
  outcome?: Outcome
  browser?: { name: string; version: string; profile: string }
}

/** No sampling loop. The only diagnostic timer is the active demand lease. */
export class CrawlDiagnostics {
  private page?: Page
  private runtime?: BrowserRuntimeInfo
  private profile = ''
  private url = ''
  private phase = 'idle'
  private detach?: () => void
  private timer?: ReturnType<typeof setTimeout>
  private current?: Observation
  private latest?: Observation
  private attachedAt = 0
  private observing = false
  private phaseStartMs = 0

  constructor(private readonly lifetimeMs: number) {}

  get active(): boolean {
    return this.observing
  }

  demand(): void {
    if (!this.observing) {
      this.observing = true
      if (this.url) this.attach()
    }
    clearTimeout(this.timer)
    this.timer = setTimeout(() => this.release(), this.lifetimeMs)
    this.timer.unref()
  }

  begin(url: string): void {
    this.url = url
    this.phase = 'readiness'
    if (this.observing) this.attach()
  }

  setPage(page?: Page, runtime?: BrowserRuntimeInfo, profile = ''): void {
    this.runtime = runtime
    this.profile = profile
    this.detach?.()
    this.detach = undefined
    this.page = page
    if (this.observing && page) {
      this.captureBrowser()
      this.listen(page)
    }
  }

  setPhase(phase: string): void {
    if (this.current) {
      // Navigation resumes after a body read. Accumulate each visit using the same rounded boundaries.
      const elapsedMs = Math.round(performance.now() - this.attachedAt)
      const { timingsMs } = this.current
      timingsMs[this.phase] = (timingsMs[this.phase] ?? 0) + (elapsedMs - this.phaseStartMs)
      this.phaseStartMs = elapsedMs
      this.current.phase = phase
    }
    this.phase = phase
  }

  finishIdle(): void {
    this.setPage()
    this.url = ''
    this.phase = 'idle'
  }

  finish(outcome: Outcome, browser?: { name: string; version: string; profile: string }): void {
    if (this.current) {
      this.setPhase('finished')
      this.current.timingsMs.observedTotal = this.phaseStartMs
      this.current.outcome = {
        code: outcome.code.slice(0, 64),
        ...(outcome.upstreamStatus ? { upstreamStatus: outcome.upstreamStatus } : {}),
        ...(outcome.cfRay ? { cfRay: outcome.cfRay } : {}),
        ...(outcome.phase ? { phase: outcome.phase.slice(0, 64) } : {}),
        ...(outcome.elapsedMs === undefined ? {} : { elapsedMs: outcome.elapsedMs }),
      }
      if (browser)
        this.current.browser = {
          name: browser.name.slice(0, 64),
          version: browser.version.slice(0, 64),
          profile: browser.profile.slice(0, 64),
        }
      this.latest = this.current
      this.current = undefined
    }
    this.setPage()
    this.url = ''
    this.phase = 'idle'
  }

  snapshot(): { active: Observation | null; latest: Observation | null } {
    return { active: this.current ?? null, latest: this.latest ?? null }
  }

  release(): void {
    clearTimeout(this.timer)
    this.timer = undefined
    this.detach?.()
    this.detach = undefined
    this.current = undefined
    this.latest = undefined
    this.observing = false
    this.attachedAt = 0
    this.phaseStartMs = 0
  }

  private attach(): void {
    this.detach?.()
    this.attachedAt = performance.now()
    this.phaseStartMs = 0
    this.current = {
      url: sanitizedUrl(this.url),
      phase: this.phase,
      attachedAt: Date.now(),
      timingsMs: {},
      resources: { requested: 0, responses: 0, failed: 0, pageErrors: 0, httpErrors: 0 },
    }
    this.captureBrowser()
    if (this.page) this.listen(this.page)
  }

  private captureBrowser(): void {
    if (this.current && this.runtime)
      this.current.browser = {
        name: this.runtime.name.slice(0, 64),
        version: this.runtime.version.slice(0, 64),
        profile: this.profile.slice(0, 64),
      }
  }

  private listen(page: Page): void {
    const request = () => {
      if (this.current) this.current.resources.requested += 1
    }
    const response = (received: HTTPResponse) => {
      if (!this.current) return
      this.current.resources.responses += 1
      if (received.status() >= 400) this.current.resources.httpErrors += 1
      if (received.request().isNavigationRequest() && received.frame() === page.mainFrame())
        this.current.response = { status: received.status(), url: sanitizedUrl(received.url()) }
    }
    const failed = () => {
      if (this.current) this.current.resources.failed += 1
    }
    const pageError = () => {
      if (this.current) this.current.resources.pageErrors += 1
    }
    page.on('request', request)
    page.on('response', response)
    page.on('requestfailed', failed)
    page.on('pageerror', pageError)
    this.detach = () => {
      page.off('request', request)
      page.off('response', response)
      page.off('requestfailed', failed)
      page.off('pageerror', pageError)
    }
  }
}
