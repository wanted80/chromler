import { readFile } from 'node:fs/promises'
import { writeAtomic } from './atomic-state.ts'

import { CrawlHttpError } from './navigation.ts'
import { CrawlContentError } from './content-validation.ts'
import { requestDefaults } from './operational-settings.ts'

export class WorkerError extends Error {
  constructor(
    readonly code: string,
    message: string,
    readonly status = 503,
    readonly retryAfterMs: number | null = null,
    readonly recoveryEligible = false,
  ) {
    super(message)
    this.name = 'WorkerError'
  }
}

/** Local provider evidence can lag behind a newly started tunnel. This never authorizes reselection. */
export class VpnVerificationPending extends WorkerError {}

type SiteState = { retryAt: number; nextAt: number; reason: string }
const EXHAUSTED = 'origin-recovery-exhausted'

/** Preserve an active exhaustion signal through any longer delay, including a torn mirror write. */
function extendCooldown(state: SiteState, retryAt: number, reason: string, now: number): void {
  const stopped = (state.reason === EXHAUSTED && state.retryAt > now) || (reason === EXHAUSTED && retryAt > now)
  if (stopped) state.reason = EXHAUSTED
  else if (retryAt >= state.retryAt) state.reason = reason
  state.retryAt = Math.max(state.retryAt, retryAt)
}

/** One serialized worker owns this state file; never share it between replicas. */
export class SitePolicy {
  private saving = Promise.resolve()
  private states = new Map<string, SiteState>()

  constructor(
    private readonly path?: string,
    private readonly spacingMs = 2000,
    private readonly rateLimitCooldownMs = requestDefaults.rateLimitCooldownMs,
    private readonly challengeCooldownMs = requestDefaults.challengeCooldownMs,
  ) {}

  /** Use the same delay for the caller and the persisted site deadline. */
  responseDelay(error: CrawlHttpError | CrawlContentError): number | null {
    let wait = error.retryAfterMs
    if (error.status === 429) wait = Math.max(this.rateLimitCooldownMs, wait ?? 0)
    if (error instanceof CrawlContentError && error.code === 'SITE_CHALLENGE')
      wait = Math.max(this.challengeCooldownMs, wait ?? 0)
    return wait
  }

  async load(): Promise<void> {
    if (!this.path) return
    const primary = await this.read(this.path)
    const mirror = await this.read(this.path + '.mirror')
    if (!primary && !mirror) return
    this.states = primary ?? new Map<string, SiteState>()
    const now = Date.now()
    for (const [origin, other] of mirror ?? []) {
      const state = this.states.get(origin) ?? { retryAt: 0, nextAt: 0, reason: '' }
      state.nextAt = Math.max(state.nextAt, other.nextAt)
      extendCooldown(state, other.retryAt, other.reason, now)
      this.states.set(origin, state)
    }
    // Repair a missing copy or an interrupted two-file commit before accepting work.
    await this.save()
  }

  private async read(path: string): Promise<Map<string, SiteState> | undefined> {
    let data: string
    try {
      data = await readFile(path, 'utf8')
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') return undefined
      throw error
    }
    const stored = JSON.parse(data) as {
      version?: number
      sites?: Record<string, SiteState>
    } | null
    if (
      !stored ||
      stored.version !== 2 ||
      !stored.sites ||
      typeof stored.sites !== 'object' ||
      Array.isArray(stored.sites)
    ) {
      throw new Error('Invalid worker policy state; refusing to discard site cooldowns')
    }
    const states = new Map<string, SiteState>()
    for (const [origin, state] of Object.entries(stored.sites)) {
      if (
        !state ||
        new URL(origin).origin !== origin ||
        Object.keys(state).some((key) => !['retryAt', 'nextAt', 'reason'].includes(key)) ||
        !Number.isSafeInteger(state.retryAt) ||
        state.retryAt < 0 ||
        !Number.isSafeInteger(state.nextAt) ||
        state.nextAt < 0 ||
        typeof state.reason !== 'string'
      ) {
        throw new Error('Invalid worker policy entry; refusing to discard site cooldowns')
      }
      states.set(origin, {
        retryAt: state.retryAt,
        nextAt: state.nextAt,
        reason: state.reason,
      })
    }
    return states
  }

  assertAvailable(origin: string, now = Date.now()): number {
    const state = this.states.get(origin)
    if (state && state.retryAt > now)
      throw new WorkerError(
        'SITE_COOLDOWN',
        'This site is cooling down; do not retry before the supplied delay',
        429,
        state.retryAt - now,
      )
    return Math.max(0, (state?.nextAt ?? 0) - now)
  }

  async record(origin: string, error?: unknown, { now = Date.now() }: { now?: number } = {}): Promise<void> {
    const state = this.states.get(origin) ?? { retryAt: 0, nextAt: 0, reason: '' }
    state.nextAt = Math.min(now + this.spacingMs, Number.MAX_SAFE_INTEGER)
    if (error instanceof CrawlHttpError || error instanceof CrawlContentError) {
      const retryAfterMs = this.responseDelay(error)
      if (retryAfterMs) {
        const retryAt = Math.min(now + retryAfterMs, Number.MAX_SAFE_INTEGER)
        const reason =
          error.status === 429
            ? 'rate-limited'
            : error instanceof CrawlContentError && error.code === 'SITE_CHALLENGE'
              ? 'challenge'
              : 'server-cooldown'
        extendCooldown(state, retryAt, reason, now)
      }
    }
    this.states.set(origin, state)
    await this.save(now)
  }

  waitMs(origin: string, now = Date.now()): number {
    const state = this.states.get(origin)
    return Math.max(0, (state?.retryAt ?? 0) - now, (state?.nextAt ?? 0) - now)
  }

  recoveryDeadline(origin: string): number {
    const state = this.states.get(origin)
    return state?.reason === EXHAUSTED ? state.retryAt : 0
  }

  /** Retain absolute stops in both site files, even if a restore omits the recovery file. */
  async mirrorOriginStops(budgets: Record<string, { retryAt: number }>): Promise<void> {
    const now = Date.now()
    let changed = false
    for (const [origin, budget] of Object.entries(budgets)) {
      if (budget.retryAt <= now || this.recoveryDeadline(origin) >= budget.retryAt) continue
      const state = this.states.get(origin) ?? { retryAt: 0, nextAt: 0, reason: '' }
      extendCooldown(state, budget.retryAt, EXHAUSTED, now)
      this.states.set(origin, state)
      changed = true
    }
    if (changed) await this.save(now)
  }

  async cooldown(origins: ReadonlySet<string>, durationMs: number, reason: string): Promise<void> {
    const now = Date.now()
    const retryAt = Math.min(now + durationMs, Number.MAX_SAFE_INTEGER)
    for (const origin of origins) {
      const state = this.states.get(origin) ?? { retryAt: 0, nextAt: 0, reason: '' }
      extendCooldown(state, retryAt, reason, now)
      this.states.set(origin, state)
    }
    await this.save()
  }

  coolingSiteCount(now = Date.now()): number {
    let count = 0
    for (const state of this.states.values()) if (state.retryAt > now) count++
    return count
  }

  snapshot(limit = Infinity): Record<string, SiteState> {
    this.prune(Date.now())
    const entries: [string, SiteState][] = []
    for (const [origin, state] of this.states) {
      if (entries.length >= limit) break
      entries.push([origin, { ...state }])
    }
    return Object.fromEntries(entries)
  }

  private prune(now: number): void {
    for (const [origin, state] of this.states) {
      if (state.nextAt <= now && state.retryAt <= now) this.states.delete(origin)
    }
  }

  private async save(now = Date.now()): Promise<void> {
    this.prune(now)
    if (!this.path) return
    const path = this.path
    this.saving = this.saving.then(async () => {
      const snapshot = {
        version: 2,
        sites: Object.fromEntries(Array.from(this.states, ([origin, state]) => [origin, { ...state }])),
      }
      await writeAtomic(path + '.mirror', snapshot)
      await writeAtomic(path, snapshot)
    })
    await this.saving
  }
}
