import { readFile } from 'node:fs/promises'
import { isIP } from 'node:net'
import { setTimeout as delay } from 'node:timers/promises'
import { writeAtomic } from './atomic-state.ts'
import { type BrowserVpnExit } from './vpn-metadata.ts'
import { type RecoverySettings } from './operational-settings.ts'
import { type SitePolicy, WorkerError, VpnVerificationPending } from './worker-policy.ts'

type RecoveryState = {
  version: 2
  phase: 'idle' | 'recovering' | 'backoff'
  deadline: number
  retryAt: number
  reselections: number
  needsReselection: boolean
  previousIp: string | null
  origins: string[]
  rejected: Record<string, Record<string, number>>
  lastError: string | null
  originBudgets: Record<string, { cycles: number; retryAt: number }>
  countedOrigins: string[]
  recoverConnection: boolean
  tunnelPhase: 'active' | 'stopping' | 'settling' | 'starting'
  startNotBefore: number
  settleMs: number
}

export class VpnRecovery {
  private state: RecoveryState = {
    version: 2,
    phase: 'idle',
    deadline: 0,
    retryAt: 0,
    reselections: 0,
    needsReselection: true,
    previousIp: null,
    origins: [],
    rejected: {},
    lastError: null,
    originBudgets: {},
    countedOrigins: [],
    recoverConnection: false,
    tunnelPhase: 'active',
    startNotBefore: 0,
    settleMs: 0,
  }
  private pending?: Promise<void>
  private saving = Promise.resolve()
  private failed = false

  constructor(
    readonly settings: RecoverySettings,
    private readonly path: string | undefined,
    private readonly hooks: {
      policy?: SitePolicy
      healthy: (signal: AbortSignal) => Promise<boolean>
      reconnect: (signal: AbortSignal) => Promise<void>
      stop: (signal: AbortSignal) => Promise<void>
      stopped: (signal: AbortSignal) => Promise<boolean>
      verify: (signal: AbortSignal) => Promise<BrowserVpnExit>
      recycled: (exit: BrowserVpnExit, signal: AbortSignal) => Promise<void>
      signal: AbortSignal
    },
  ) {}

  async load(): Promise<void> {
    if (!this.path) return
    let data: unknown
    try {
      data = JSON.parse(await readFile(this.path, 'utf8')) as unknown
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') return
      throw new Error('Recovery state is unreadable; refusing to discard persisted deadlines', { cause: error })
    }
    const state = data as RecoveryState | null
    if (
      !state ||
      state.version !== 2 ||
      !['idle', 'recovering', 'backoff'].includes(state.phase) ||
      ![state.deadline, state.retryAt, state.reselections].every((n) => Number.isSafeInteger(n) && n >= 0) ||
      typeof state.needsReselection !== 'boolean' ||
      !(state.previousIp === null || isIP(state.previousIp) === 4) ||
      !Array.isArray(state.origins) ||
      !state.origins.every((origin) => typeof origin === 'string' && new URL(origin).origin === origin) ||
      !state.rejected ||
      typeof state.rejected !== 'object' ||
      Array.isArray(state.rejected) ||
      !(state.lastError === null || typeof state.lastError === 'string')
    )
      throw new Error('Invalid recovery state; refusing to discard persisted deadlines')
    for (const [origin, addresses] of Object.entries(state.rejected)) {
      if (
        new URL(origin).origin !== origin ||
        !addresses ||
        typeof addresses !== 'object' ||
        Array.isArray(addresses) ||
        Object.entries(addresses).some(([ip, until]) => isIP(ip) !== 4 || !Number.isSafeInteger(until) || until < 0)
      )
        throw new Error('Invalid rejected-exit state')
    }
    if (
      !state.originBudgets ||
      typeof state.originBudgets !== 'object' ||
      Array.isArray(state.originBudgets) ||
      !Array.isArray(state.countedOrigins) ||
      !state.countedOrigins.every((origin) => state.origins.includes(origin)) ||
      typeof state.recoverConnection !== 'boolean' ||
      Object.entries(state.originBudgets).some(
        ([origin, budget]) =>
          new URL(origin).origin !== origin ||
          !budget ||
          !Number.isSafeInteger(budget.cycles) ||
          budget.cycles < 0 ||
          !Number.isSafeInteger(budget.retryAt) ||
          budget.retryAt < 0,
      )
    )
      throw new Error('Invalid origin recovery budget; refusing to discard persisted limits')
    if (
      !['active', 'stopping', 'settling', 'starting'].includes(state.tunnelPhase) ||
      ![state.startNotBefore, state.settleMs].every((n) => Number.isSafeInteger(n) && n >= 0) ||
      (state.tunnelPhase !== 'active' && (state.settleMs === 0 || state.needsReselection)) ||
      (state.tunnelPhase === 'active' && state.startNotBefore !== 0) ||
      (['settling', 'starting'].includes(state.tunnelPhase) && state.startNotBefore === 0) ||
      (state.phase === 'idle' && state.tunnelPhase !== 'active')
    )
      throw new Error('Invalid tunnel settlement state; refusing to discard persisted deadlines')
    this.state = state
    await this.hooks.policy?.mirrorOriginStops(state.originBudgets)
    if (state.phase === 'recovering' && state.deadline <= Date.now()) await this.backoff('RECOVERY_INTERRUPTED')
  }

  snapshot(limit = 100) {
    const origins: RecoveryState['originBudgets'] = {}
    let count = 0
    for (const origin in this.state.originBudgets) {
      if (count++ >= limit) break
      origins[origin] = { ...this.state.originBudgets[origin] }
    }
    return {
      enabled: this.settings.enabled,
      phase: this.state.phase,
      deadline: this.state.deadline || null,
      retryAt: this.state.retryAt || null,
      reselections: this.state.reselections,
      lastError: this.state.lastError,
      running: !!this.pending,
      stateFailed: this.failed,
      tunnelPhase: this.state.tunnelPhase,
      startNotBefore: this.state.startNotBefore || null,
      origins,
    }
  }

  get blocked(): boolean {
    return (this.settings.enabled && this.state.phase !== 'idle') || !!this.pending || this.failed
  }

  rejected(origin: string, ip: string): boolean {
    return (this.state.rejected[origin]?.[ip] ?? 0) > Date.now()
  }

  originFailure(origin: string, now = Date.now()): WorkerError | undefined {
    const retryAt = Math.max(
      this.state.originBudgets[origin]?.retryAt ?? 0,
      this.hooks.policy?.recoveryDeadline(origin) ?? 0,
    )
    if (retryAt > now)
      return new WorkerError(
        'SITE_VPN_RECOVERY_EXHAUSTED',
        'Recovery did not restore access to this origin; stop its batch until the supplied delay expires',
        503,
        retryAt - now,
      )
    return undefined
  }

  async recordSuccess(origins: Iterable<string>): Promise<void> {
    let changed = false
    for (const origin of origins) {
      if (this.state.originBudgets[origin] && !this.originFailure(origin)) {
        delete this.state.originBudgets[origin]
        changed = true
      }
    }
    if (changed) await this.save()
  }

  async recordDenial(origin: string): Promise<void> {
    const blocked = this.originFailure(origin)
    if (blocked) throw blocked
    const budget = this.state.originBudgets[origin]
    if (budget?.retryAt && budget.retryAt <= Date.now()) {
      delete this.state.originBudgets[origin]
      await this.save()
    } else if (
      budget &&
      budget.cycles >= this.settings.maxOriginRecoveryCycles &&
      !this.state.countedOrigins.includes(origin)
    ) {
      this.suspendOrigin(origin)
      await this.save()
      throw this.originFailure(origin)!
    }
  }

  private suspendOrigin(origin: string): void {
    const budget = (this.state.originBudgets[origin] ??= { cycles: 0, retryAt: 0 })
    budget.retryAt = Math.max(budget.retryAt, Date.now() + this.settings.originFailureCooldownMs)
    this.state.origins = this.state.origins.filter((value) => value !== origin)
    this.state.countedOrigins = this.state.countedOrigins.filter((value) => value !== origin)
  }

  private countOrigin(origin: string): void {
    if (this.state.countedOrigins.includes(origin)) return
    const budget = (this.state.originBudgets[origin] ??= { cycles: 0, retryAt: 0 })
    budget.cycles += 1
    this.state.countedOrigins.push(origin)
  }

  async request(origin?: string, ip?: string): Promise<void> {
    if (!this.settings.enabled) throw new WorkerError('VPN_UNAVAILABLE', 'Chromler VPN recovery is disabled')
    if (this.failed) throw new WorkerError('STATE_UNAVAILABLE', 'Recovery state could not be persisted')
    if (origin) await this.recordDenial(origin)
    const now = Date.now()
    for (const [savedOrigin, addresses] of Object.entries(this.state.rejected)) {
      for (const [address, expiry] of Object.entries(addresses)) if (expiry <= now) delete addresses[address]
      if (!Object.keys(addresses).length) delete this.state.rejected[savedOrigin]
    }
    if (origin) {
      if (!this.state.origins.includes(origin)) this.state.origins.push(origin)
      if (this.state.phase === 'recovering' && this.state.reselections > 0) this.countOrigin(origin)
      if (ip) {
        const addresses = (this.state.rejected[origin] ??= {})
        addresses[ip] = Math.max(addresses[ip] ?? 0, now + this.settings.rejectedExitRetentionMs)
      }
    } else this.state.recoverConnection = true
    if (this.state.phase === 'idle') {
      this.state.previousIp = ip ?? null
      this.state.needsReselection = true
    }
    await this.save()
    // Waiters join the same operation. Their request abort signals never own recovery.
    await this.resume()
  }

  async resume(): Promise<void> {
    if (!this.settings.enabled || this.failed || this.state.retryAt > Date.now()) return
    if (this.state.phase === 'idle' && !this.state.origins.length && !this.state.recoverConnection) return
    this.pending ??= this.run().finally(() => {
      this.pending = undefined
    })
    await this.pending
  }

  private async run(): Promise<void> {
    if (!this.state.origins.length && !this.state.recoverConnection && this.state.tunnelPhase === 'active') {
      this.finishCycle('SITE_VPN_RECOVERY_EXHAUSTED')
      await this.save()
      return
    }
    let admittedAt: number | undefined
    if (this.state.phase !== 'recovering') {
      admittedAt = Date.now()
      this.state.phase = 'recovering'
      this.state.deadline = admittedAt + this.settings.cycleTimeoutMs
      if (!this.state.needsReselection) admittedAt = undefined
      this.state.reselections = 0
      this.state.retryAt = 0
      this.state.countedOrigins = []
      await this.save()
    }
    const signal = AbortSignal.any([
      this.hooks.signal,
      AbortSignal.timeout(Math.max(1, this.state.deadline - Date.now())),
    ])
    try {
      for (;;) {
        signal.throwIfAborted()
        if (this.state.needsReselection) {
          if (this.state.reselections >= this.settings.maxReselections) {
            await this.backoff('RECOVERY_EXHAUSTED')
            return
          }
          // Charge the initial state write to the admitted attempt. Resumed and later
          // attempts must still fit their full reservation in the remaining cycle.
          const now = Date.now()
          const required =
            this.settings.tunnelSettleMs + this.settings.reconnectTimeoutMs + 2 * this.settings.controlTimeoutMs
          if (
            this.state.deadline - (admittedAt ?? now) < required ||
            this.state.deadline - now <= this.settings.tunnelSettleMs
          ) {
            await this.backoff('RECOVERY_EXHAUSTED')
            return
          }
          admittedAt = undefined
          for (const origin of this.state.origins.slice()) {
            if (this.state.countedOrigins.includes(origin)) continue
            try {
              await this.recordDenial(origin)
            } catch (error) {
              if (!(error instanceof WorkerError && error.code === 'SITE_VPN_RECOVERY_EXHAUSTED')) throw error
              continue
            }
            this.countOrigin(origin)
          }
          if (!this.state.origins.length && !this.state.recoverConnection) {
            this.finishCycle('SITE_VPN_RECOVERY_EXHAUSTED')
            await this.save()
            return
          }
          this.state.reselections += 1
          this.state.needsReselection = false
          this.state.tunnelPhase = 'stopping'
          this.state.settleMs = this.settings.tunnelSettleMs
          await this.save() // A restart cannot reset this cycle's reselection budget.
        }
        await this.reconnectTunnel(signal)
        const reconnectDeadline = Math.min(this.state.deadline, Date.now() + this.settings.reconnectTimeoutMs)
        let healthy = false
        while (Date.now() < reconnectDeadline) {
          signal.throwIfAborted()
          healthy = await this.hooks.healthy(signal)
          if (healthy) break
          await delay(Math.min(this.settings.pollIntervalMs, Math.max(1, reconnectDeadline - Date.now())), undefined, {
            signal,
          })
        }
        if (healthy) {
          // Retry verification of this same tunnel after backoff, also across restarts.
          let exit: BrowserVpnExit
          try {
            exit = await this.verifyExit(signal, reconnectDeadline)
          } catch {
            await this.backoff('EXIT_VERIFICATION_FAILED')
            return
          }
          signal.throwIfAborted()
          if (
            (!this.state.origins.length || exit.ip !== this.state.previousIp) &&
            !this.state.origins.some((origin) => this.rejected(origin, exit.ip))
          ) {
            try {
              await this.hooks.recycled(exit, signal)
            } catch {
              await this.backoff('BROWSER_RESTART_FAILED')
              return
            }
            this.finishCycle()
            await this.save()
            return
          }
        }
        this.state.needsReselection = true
        await this.save()
        if (this.state.reselections >= this.settings.maxReselections) {
          await this.backoff('RECOVERY_EXHAUSTED')
          return
        }
        await delay(this.settings.reselectionDelayMs, undefined, { signal })
      }
    } catch (error) {
      if (this.failed) throw error
      await this.backoff(this.hooks.signal.aborted ? 'RECOVERY_INTERRUPTED' : 'RECOVERY_FAILED')
    }
  }

  private async verifyExit(signal: AbortSignal, deadline: number): Promise<BrowserVpnExit> {
    const verificationSignal = AbortSignal.any([signal, AbortSignal.timeout(Math.max(1, deadline - Date.now()))])
    for (;;) {
      verificationSignal.throwIfAborted()
      try {
        const exit = await this.hooks.verify(verificationSignal)
        verificationSignal.throwIfAborted()
        return exit
      } catch (error) {
        if (!(error instanceof VpnVerificationPending) || verificationSignal.aborted) throw error
        await delay(Math.min(this.settings.pollIntervalMs, Math.max(1, deadline - Date.now())), undefined, {
          signal: verificationSignal,
        })
      }
    }
  }

  private async reconnectTunnel(signal: AbortSignal): Promise<void> {
    if (this.state.tunnelPhase === 'active') return
    // A crash after the start request may leave a running tunnel. Verify it rather than starting it twice.
    if (this.state.tunnelPhase === 'starting') {
      if (!(await this.hooks.stopped(signal))) {
        this.state.tunnelPhase = 'active'
        this.state.startNotBefore = 0
        await this.save()
        return
      }
      this.state.tunnelPhase = 'stopping'
      await this.save()
    }
    for (;;) {
      signal.throwIfAborted()
      if (this.state.tunnelPhase === 'stopping') {
        await this.hooks.stop(signal)
        if (!(await this.hooks.stopped(signal))) throw new Error('Browser tunnel shutdown was not confirmed')
        this.state.startNotBefore = Math.max(this.state.startNotBefore, Date.now() + this.state.settleMs)
        this.state.tunnelPhase = 'settling'
        await this.save()
      }
      if (!(await this.hooks.stopped(signal))) {
        // An unexpected restart invalidates the quiet interval. Reserve another attempt before stopping it.
        if (this.state.reselections >= this.settings.maxReselections)
          throw new Error('Browser tunnel restarted during settlement; reselection budget exhausted')
        this.state.reselections += 1
        this.state.tunnelPhase = 'stopping'
        await this.save()
        continue
      }
      const remaining = this.state.startNotBefore - Date.now()
      if (remaining <= 0) break
      await delay(Math.min(this.settings.pollIntervalMs, remaining), undefined, { signal })
    }
    signal.throwIfAborted()
    this.state.tunnelPhase = 'starting'
    await this.save()
    await this.hooks.reconnect(signal)
    this.state.tunnelPhase = 'active'
    this.state.startNotBefore = 0
    await this.save()
  }

  private async backoff(code: string): Promise<void> {
    for (const origin of this.state.origins.slice()) {
      if ((this.state.originBudgets[origin]?.cycles ?? 0) >= this.settings.maxOriginRecoveryCycles)
        this.suspendOrigin(origin)
    }
    if (!this.state.origins.length && !this.state.recoverConnection && this.state.tunnelPhase === 'active') {
      this.finishCycle('SITE_VPN_RECOVERY_EXHAUSTED')
      await this.save()
      return
    }
    this.state.phase = 'backoff'
    this.state.retryAt = Math.max(this.state.retryAt, Date.now() + this.settings.backoffMs)
    this.state.lastError = code
    await this.save()
  }

  private finishCycle(code: string | null = null): void {
    this.state.phase = 'idle'
    this.state.deadline = 0
    this.state.retryAt = 0
    this.state.origins = []
    this.state.countedOrigins = []
    this.state.recoverConnection = false
    this.state.previousIp = null
    this.state.needsReselection = true
    this.state.lastError = code
  }

  private async save(): Promise<void> {
    if (!this.path) return
    const path = this.path
    this.saving = this.saving.then(async () => {
      await this.hooks.policy?.mirrorOriginStops(this.state.originBudgets)
      await writeAtomic(path, this.state)
    })
    try {
      await this.saving
    } catch {
      this.failed = true
      throw new WorkerError('STATE_UNAVAILABLE', 'Recovery state could not be persisted')
    }
  }
}

function controlSignal(timeoutMs: number, signal?: AbortSignal) {
  const timeout = AbortSignal.timeout(timeoutMs)
  return signal ? AbortSignal.any([signal, timeout]) : timeout
}

function tunnelRequest(keyPath: string, request: typeof fetch, status: 'running' | 'stopped' = 'running') {
  return async (method: 'GET' | 'PUT', signal: AbortSignal): Promise<Response> => {
    signal.throwIfAborted()
    const key = (await readFile(keyPath, { encoding: 'utf8', signal })).trim()
    if (!/^[a-f0-9]{64}$/.test(key)) throw new Error('Invalid browser tunnel control credential')
    const response = await request('http://127.0.0.1:8000/v1/vpn/status', {
      method,
      // Do not pool idle control sockets across checks or tunnel transitions.
      headers: { 'Content-Type': 'application/json', 'X-API-Key': key, Connection: 'close' },
      ...(method === 'PUT' ? { body: JSON.stringify({ status }) } : {}),
      redirect: 'error',
      signal,
    })
    if (!response.ok) {
      await response.body?.cancel().catch(() => undefined)
      throw new Error('Browser tunnel control failed')
    }
    return response
  }
}

const transientStatusCodes = new Set([
  'ECONNRESET',
  'ECONNREFUSED',
  'EPIPE',
  'ETIMEDOUT',
  'UND_ERR_SOCKET',
  'UND_ERR_CONNECT_TIMEOUT',
  'UND_ERR_HEADERS_TIMEOUT',
  'UND_ERR_BODY_TIMEOUT',
])
const statusRetryDelays = [100, 300, 900]

export function createTunnelStatus(timeoutMs: number, keyPath = '/run/browser-control/key', request = fetch) {
  const control = tunnelRequest(keyPath, request)
  const read = async (deadline: AbortSignal): Promise<'running' | 'stopped'> => {
    const response = await control('GET', deadline)
    const value: unknown = await response.json()
    if (
      !value ||
      typeof value !== 'object' ||
      !('status' in value) ||
      (value.status !== 'running' && value.status !== 'stopped')
    )
      throw new Error('Invalid browser tunnel status')
    return value.status
  }
  return async (signal?: AbortSignal): Promise<'running' | 'stopped'> => {
    // Retry only a lost status read. The entire read shares one deadline, including backoff.
    const deadline = controlSignal(timeoutMs, signal)
    const started = performance.now()
    let firstSocketCode: string | undefined
    let retries = 0
    let tunnelStatus: 'running' | 'stopped' | null = null
    try {
      for (;;) {
        try {
          tunnelStatus = await read(deadline)
          return tunnelStatus
        } catch (error) {
          deadline.throwIfAborted()
          const cause = error instanceof Error ? error.cause : undefined
          const code = cause instanceof Error && 'code' in cause ? cause.code : undefined
          if (typeof code !== 'string' || !transientStatusCodes.has(code)) throw error
          if (retries === statusRetryDelays.length)
            throw new Error('Gluetun browser status read failed (' + code + ')', { cause: error })
          if (!firstSocketCode) {
            firstSocketCode = code
            console.warn('Retrying Gluetun browser status read (' + code + ')')
          }
          await delay(statusRetryDelays[retries], undefined, { signal: deadline })
          retries++
        }
      }
    } finally {
      if (firstSocketCode) {
        let outcome = tunnelStatus ? 'success' : 'failed'
        if (!tunnelStatus && deadline.aborted) {
          const reason: unknown = deadline.reason
          outcome = reason instanceof DOMException && reason.name === 'TimeoutError' ? 'timeout' : 'cancelled'
        }
        const elapsedMs = Math.round(performance.now() - started)
        const summary = { outcome, tunnelStatus, firstSocketCode, retries, elapsedMs }
        console.log('Gluetun browser status read: ' + JSON.stringify(summary))
      }
    }
  }
}

export function createTunnelControl(
  timeoutMs: number,
  keyPath = '/run/browser-control/key',
  request = fetch,
  status: 'running' | 'stopped' = 'running',
) {
  const control = tunnelRequest(keyPath, request, status)
  return async (signal: AbortSignal): Promise<void> => {
    const response = await control('PUT', controlSignal(timeoutMs, signal))
    await response.body?.cancel()
  }
}
