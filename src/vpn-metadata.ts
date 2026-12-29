import { readFile } from 'node:fs/promises'
import { isIP } from 'node:net'
import { setTimeout as delay } from 'node:timers/promises'
import { writeAtomic } from './atomic-state.ts'
import { abortable } from './deadline.ts'
import { getBrowserProfileCountry, type BrowserProfileCountry } from './browser-profiles/countries.ts'
import { httpVpnCountry, type HttpVpnStatus } from './http-vpn-status.ts'
import { parseRetryAfter } from './navigation.ts'
import { vpnMetadataDefaults, verificationDefaults } from './operational-settings.ts'
import { SitePolicy, VpnVerificationPending, WorkerError } from './worker-policy.ts'
import { metadataServices, type MetadataService } from './vpn-metadata-transport.ts'

export type BrowserVpnExit = { ip: string; country: BrowserProfileCountry }

export type VpnRole = 'browser' | 'http'
export type MetadataObservation = {
  healthy: boolean
  healthySince?: number
  version: string
  providerIp: string
  countries: readonly string[]
  metadata: unknown
}
type Exit = HttpVpnStatus & { source: 'gluetun' | 'recovered'; verifiedAt: number | null; version: string }
type Retry = { failures: number; retryAt: number }
class UnusedLookup extends Error {}
type State = {
  observation?: MetadataObservation
  fingerprint?: string
  contradictedFingerprint?: string
  healthySince?: number
  observedAt: number
  generation: number
  exit?: Exit
  reason: string | null
  tunnelFailed: boolean
  pending?: Promise<HttpVpnStatus>
  waiters: Set<AbortSignal | undefined>
  sampling?: Promise<MetadataObservation>
  transition?: string
  revalidation?: ReturnType<typeof setTimeout>
}
const roles = ['browser', 'http'] as const
const emptyState = (): State => ({
  observedAt: 0,
  generation: 0,
  reason: 'metadata pending',
  tunnelFailed: false,
  waiters: new Set(),
})
const validDeadline = (n: unknown): n is number => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0
const validRetryAt = (n: unknown): n is number => typeof n === 'number' && Number.isInteger(n) && n >= 0

/** One owner for both transports, scheduled recovery, guarded work and operator checks. */
export class VpnMetadataCoordinator {
  private readonly states = { browser: emptyState(), http: emptyState() }
  private readonly policy: SitePolicy
  private readonly shutdown = new AbortController()
  private persisted = {
    version: 1,
    roles: { browser: { failures: 0, retryAt: 0 }, http: { failures: 0, retryAt: 0 } },
    services: { ipify: 0, ifconfig: 0 },
  }
  private saving = Promise.resolve()
  private failed = false
  private loaded?: Promise<void>
  private timer?: ReturnType<typeof setInterval>
  private readonly gates = { ipify: Promise.resolve(), ifconfig: Promise.resolve() }

  constructor(
    private readonly options: {
      observe: (role: VpnRole) => Promise<MetadataObservation>
      request: (role: VpnRole, service: MetadataService, signal: AbortSignal) => Promise<Response>
      path?: string
      timing?: typeof vpnMetadataDefaults
      verification?: typeof verificationDefaults & { cacheMs: number; expectedIps: string[]; forbiddenIps: string[] }
      now?: () => number
      log?: (message: string) => void
    },
  ) {
    this.policy = new SitePolicy(options.path ? options.path + '.vpn-lookup' : undefined)
  }

  private get timing() {
    return this.options.timing ?? vpnMetadataDefaults
  }
  private now() {
    return this.options.now?.() ?? Date.now()
  }

  load(): Promise<void> {
    this.loaded ??= (async () => {
      await this.policy.load()
      if (!this.options.path) return
      let data: typeof this.persisted
      try {
        data = JSON.parse(await readFile(this.options.path + '.vpn-metadata', 'utf8')) as typeof data
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code === 'ENOENT') return
        throw error
      }
      if (
        data?.version !== 1 ||
        !data.roles ||
        !data.services ||
        roles.some((role) => !validRetryAt(data.roles[role]?.retryAt) || !validDeadline(data.roles[role]?.failures)) ||
        !validDeadline(data.services.ipify) ||
        !validDeadline(data.services.ifconfig)
      )
        throw new Error('Invalid VPN metadata deadlines; refusing to discard them')
      // Earlier versions could save an oversized deadline after parsing a saturated Retry-After.
      for (const role of roles) data.roles[role].retryAt = Math.min(Number.MAX_SAFE_INTEGER, data.roles[role].retryAt)
      this.persisted = data
      // Successful exit/country evidence is deliberately never restored from disk.
    })().catch(() => {
      this.failed = true
      throw new WorkerError('VPN_UNAVAILABLE', 'VPN metadata state unavailable')
    })
    return this.loaded
  }

  private async save() {
    this.saving = this.saving
      .then(async () => {
        if (this.options.path) await writeAtomic(this.options.path + '.vpn-metadata', this.persisted)
      })
      .catch((error: unknown) => {
        this.failed = true
        throw error
      })
    await this.saving
  }

  private country(role: VpnRole, value: string, pool: readonly string[]) {
    const country = httpVpnCountry(value)
    if (
      !country ||
      !pool.some((name) => httpVpnCountry(name)?.code === country.code) ||
      (role === 'browser' && !getBrowserProfileCountry(country.code))
    )
      throw new Error('country outside the applied pool or browser profiles')
    return country
  }

  private allowedIp(role: VpnRole, ip: string) {
    const restriction = this.options.verification
    if (
      isIP(ip) !== 4 ||
      (role === 'browser' &&
        restriction &&
        (restriction.forbiddenIps.includes(ip) ||
          (restriction.expectedIps.length && !restriction.expectedIps.includes(ip))))
    )
      throw new Error('invalid or disallowed IPv4 exit')
  }

  private evidence(role: VpnRole, observation: MetadataObservation) {
    const value = observation.metadata
    if (
      !value ||
      typeof value !== 'object' ||
      !('public_ip' in value) ||
      typeof value.public_ip !== 'string' ||
      !('country' in value) ||
      typeof value.country !== 'string'
    )
      throw new Error('malformed Gluetun metadata')
    const ip = value.public_ip.trim()
    const provider = observation.providerIp.trim()
    if (ip) this.allowedIp(role, ip)
    if (provider) this.allowedIp(role, provider)
    if (ip && provider && ip !== provider) throw new Error('conflicting Gluetun IP evidence')
    const country = value.country.trim() ? this.country(role, value.country, observation.countries) : undefined
    return { ip: ip || provider, country, complete: !!(ip && provider && country) }
  }

  private async sample(role: VpnRole): Promise<MetadataObservation> {
    const state = this.states[role]
    state.sampling ??= (async () => {
      state.tunnelFailed = false
      try {
        const observation = await this.options.observe(role)
        const fingerprint = JSON.stringify([
          observation.version,
          observation.providerIp,
          observation.countries,
          observation.metadata,
        ])
        if (!observation.healthy || fingerprint !== state.fingerprint) {
          clearTimeout(state.revalidation)
          state.generation++
          state.exit = undefined
          state.healthySince = undefined
        }
        state.observation = observation
        state.fingerprint = fingerprint
        state.observedAt = this.now()
        state.tunnelFailed = !observation.healthy
        if (!observation.healthy) throw new Error('tunnel health failed')
        const since = role === 'http' ? observation.healthySince : undefined
        state.healthySince ??=
          since !== undefined && validDeadline(since) && since <= state.observedAt ? since : state.observedAt
        const evidence = this.evidence(role, observation)
        if (
          evidence.complete &&
          state.contradictedFingerprint !== fingerprint &&
          (!state.exit || state.exit.source !== 'gluetun')
        ) {
          state.exit = {
            healthy: true,
            exitIp: evidence.ip,
            country: evidence.country!.name,
            countryCode: evidence.country!.code,
            source: 'gluetun',
            verifiedAt: null,
            version: fingerprint,
          }
          state.reason = null
        }
        return observation
      } catch (error) {
        clearTimeout(state.revalidation)
        state.exit = undefined
        state.healthySince = undefined
        state.generation++
        state.reason =
          error instanceof Error && state.observation?.healthy
            ? 'verification failed: ' + error.message
            : 'tunnel or local evidence unavailable'
        throw this.unavailable(role)
      } finally {
        this.log(role)
      }
    })().finally(() => {
      state.sampling = undefined
    })
    return state.sampling
  }

  private usable(role: VpnRole): Exit | undefined {
    const state = this.states[role]
    if (
      this.failed ||
      this.shutdown.signal.aborted ||
      !state.observation?.healthy ||
      this.now() - state.observedAt > this.timing.healthIntervalMs * 2
    )
      return undefined
    const exit = state.exit
    if (
      exit?.source === 'recovered' &&
      (exit.verifiedAt === null || this.now() - exit.verifiedAt >= this.timing.maxAgeMs)
    )
      return undefined
    return exit
  }

  private verified(role: VpnRole): boolean {
    const exit = this.usable(role)
    return (
      !!exit &&
      exit.verifiedAt !== null &&
      this.now() - exit.verifiedAt <
        (exit.source === 'recovered' ? this.timing.maxAgeMs : (this.options.verification?.cacheMs ?? 60000))
    )
  }

  private unavailable(role: VpnRole): WorkerError {
    const state = this.states[role]
    const wait = Math.max(
      0,
      this.persisted.roles[role].retryAt - this.now(),
      state.healthySince === undefined || state.exit?.source === 'gluetun'
        ? 0
        : state.healthySince + this.timing.recoveryDelayMs - this.now(),
    )
    const message = (role === 'http' ? 'HTTP' : 'Browser') + ' VPN ' + (state.reason ?? 'metadata pending')
    return state.tunnelFailed
      ? new WorkerError('VPN_UNAVAILABLE', message, 503, null, true)
      : new VpnVerificationPending('VPN_UNAVAILABLE', message, 503, wait || null)
  }

  /** Cached only: status/dashboard reads never initiate external traffic. */
  status(role: VpnRole): HttpVpnStatus {
    const exit = this.usable(role)
    if (!exit) throw this.unavailable(role)
    const { healthy, exitIp, country, countryCode } = exit
    return { healthy, exitIp, country, countryCode }
  }

  snapshot(role: VpnRole) {
    const state = this.states[role]
    const exit = this.usable(role)
    return {
      healthy: !!exit,
      verified: this.verified(role),
      exitIp: exit?.exitIp ?? null,
      country: exit?.country ?? null,
      countryCode: exit?.countryCode ?? null,
      source: exit?.source ?? null,
      verifiedAt: state.exit?.verifiedAt ?? null,
      failureReason: this.failed
        ? 'metadata state unavailable'
        : (state.reason ?? (exit ? null : 'metadata expired or pending')),
      nextRetryAt:
        exit && state.reason === null
          ? null
          : Math.max(
              this.persisted.roles[role].retryAt,
              !exit && state.healthySince !== undefined ? state.healthySince + this.timing.recoveryDelayMs : 0,
            ) || null,
    }
  }

  private log(role: VpnRole) {
    const snapshot = this.snapshot(role)
    // Log the first independent check of this exit, without repeating every cache renewal.
    const transition = JSON.stringify([
      snapshot.source,
      snapshot.healthy,
      snapshot.verifiedAt !== null,
      snapshot.failureReason,
      snapshot.nextRetryAt,
    ])
    if (this.states[role].transition === transition) return
    this.states[role].transition = transition
    this.options.log?.('VPN metadata ' + role + ': ' + JSON.stringify(snapshot))
  }

  private scheduleRevalidation(role: VpnRole) {
    const state = this.states[role]
    clearTimeout(state.revalidation)
    if (!this.timer || this.shutdown.signal.aborted || state.exit?.source !== 'recovered') return
    const at = Math.max(state.exit.verifiedAt! + this.timing.revalidateMs, this.persisted.roles[role].retryAt)
    state.revalidation = setTimeout(
      () => {
        void this.check(role)
          .catch(() => undefined)
          .finally(() => this.scheduleRevalidation(role))
      },
      Math.max(1, Math.min(2147483647, at - this.now())),
    )
    state.revalidation.unref()
  }

  private async lookup(role: VpnRole, service: MetadataService): Promise<string> {
    // A scheduled refresh has no signal. Once dispatched, finish reading even if all callers leave
    // so a provider's Retry-After still applies to both roles.
    const needed = () => Array.from(this.states[role].waiters).some((signal) => !signal?.aborted)
    // FIFO per provider prevents one role starving the other at the same polling boundary.
    const previous = this.gates[service]
    let release!: () => void
    this.gates[service] = new Promise<void>((resolve) => {
      release = resolve
    })
    try {
      await abortable(previous, this.shutdown.signal)
      if (!needed()) throw new UnusedLookup()
      const origin = new URL(metadataServices[service]).origin
      const cooldown = this.policy.waitMs(origin, this.now())
      const spacing = Math.max(0, this.persisted.services[service] - this.now())
      if (cooldown > 0 || (service === 'ifconfig' && spacing > 0))
        throw new VpnVerificationPending(
          'VPN_UNAVAILABLE',
          'metadata service cooling down',
          503,
          Math.max(cooldown, spacing),
        )
      if (spacing > 0) await delay(spacing, undefined, { signal: this.shutdown.signal })
      if (this.failed) throw new Error('metadata state unavailable')
      if (!needed()) throw new UnusedLookup()
      const previousSlot = this.persisted.services[service]
      this.persisted.services[service] =
        this.now() + (service === 'ifconfig' ? this.timing.ifconfigIntervalMs : this.timing.ipifyIntervalMs)
      await this.save()
      if (!needed()) {
        this.persisted.services[service] = previousSlot
        await this.save()
        throw new UnusedLookup()
      }
      this.shutdown.signal.throwIfAborted()
      const timeout =
        role === 'browser' && service === 'ipify'
          ? Math.min(
              this.timing.requestTimeoutMs,
              this.options.verification?.lookupTimeoutMs ?? verificationDefaults.lookupTimeoutMs,
            )
          : this.timing.requestTimeoutMs
      const signal = AbortSignal.any([this.shutdown.signal, AbortSignal.timeout(timeout)])
      const response = await abortable(this.options.request(role, service, signal), signal)
      const denied = [403, 429].includes(response.status) || response.headers.get('cf-mitigated') === 'challenge'
      const retry = parseRetryAfter(response.headers.get('retry-after') ?? undefined)
      if (denied || retry) {
        const duration = Math.max(
          denied ? (this.options.verification?.deniedCooldownMs ?? verificationDefaults.deniedCooldownMs) : 0,
          retry ?? 0,
        )
        try {
          await this.policy.cooldown(new Set([origin]), duration, 'metadata-cooldown')
        } catch (error) {
          this.failed = true
          throw error
        }
      }
      if (!response.ok || denied) {
        await response.body?.cancel().catch(() => undefined)
        const wait = this.policy.waitMs(origin, this.now())
        if (wait) throw new VpnVerificationPending('VPN_UNAVAILABLE', 'metadata service cooling down', 503, wait)
        throw new Error('metadata service refused the request')
      }
      const reader = response.body?.getReader()
      if (!reader) throw new Error('empty metadata response')
      const chunks: Uint8Array[] = []
      let size = 0
      try {
        for (;;) {
          const chunk = await abortable(reader.read(), signal)
          if (chunk.done) break
          const value: unknown = chunk.value
          if (!(value instanceof Uint8Array)) throw new Error('invalid metadata response stream')
          size += value.byteLength
          if (size > 16384) throw new Error('metadata response exceeded 16 KiB')
          chunks.push(value)
        }
      } finally {
        await reader.cancel().catch(() => undefined)
      }
      return Buffer.concat(chunks).toString('utf8').trim()
    } finally {
      release()
    }
  }

  async check(role: VpnRole, fresh = false, signal?: AbortSignal): Promise<HttpVpnStatus> {
    const wait = <T>(operation: Promise<T>) => (signal ? abortable(operation, signal) : operation)
    signal?.throwIfAborted()
    await wait(this.load())
    signal?.throwIfAborted()
    if (this.failed || this.shutdown.signal.aborted) throw this.unavailable(role)
    const observation = await wait(this.sample(role))
    // A caller can leave during a shared observation. It must not start a new provider lookup.
    signal?.throwIfAborted()
    if (this.failed || this.shutdown.signal.aborted) throw this.unavailable(role)
    const state = this.states[role]
    // Share only the lookup. Each caller decides whether cached evidence is acceptable.
    const waitForLookup = async (pending: Promise<HttpVpnStatus>) => {
      state.waiters.add(signal)
      try {
        return await wait(pending)
      } catch (error) {
        signal?.throwIfAborted()
        // A live caller may have joined while the unused reservation was being released.
        if (error instanceof UnusedLookup) return this.check(role, fresh, signal)
        if (!fresh && this.verified(role)) return this.status(role)
        throw error
      }
    }
    if (state.pending) return waitForLookup(state.pending)
    const evidence = this.evidence(role, observation)
    const exit = this.usable(role)
    if (
      !fresh &&
      exit &&
      ((exit.source === 'gluetun' && role === 'http') ||
        (exit.verifiedAt !== null &&
          this.now() - exit.verifiedAt <
            (exit.source === 'recovered' ? this.timing.revalidateMs : (this.options.verification?.cacheMs ?? 60000))))
    )
      return this.status(role)
    if (!evidence.complete && this.now() < state.healthySince! + this.timing.recoveryDelayMs) {
      state.reason = 'metadata pending; waiting for sustained tunnel health'
      this.log(role)
      throw this.unavailable(role)
    }
    if (this.now() < this.persisted.roles[role].retryAt) {
      if (!fresh && this.verified(role)) return this.status(role)
      throw this.unavailable(role)
    }
    const generation = state.generation
    const fingerprint = state.fingerprint!
    state.pending = (async () => {
      const retry: Retry = this.persisted.roles[role]
      const previousRetryAt = retry.retryAt
      const backoff = Math.min(this.timing.retryMaxMs, this.timing.retryInitialMs * 2 ** Math.min(retry.failures, 20))
      retry.retryAt = this.now() + backoff
      await this.save() // A worker crash cannot turn an in-flight request into an immediate retry.
      try {
        const ip = await this.lookup(role, 'ipify')
        // A newly observed address invalidates any earlier successful verification immediately.
        if (state.exit?.exitIp !== ip) state.exit = undefined
        if (evidence.ip && evidence.ip !== ip) {
          state.contradictedFingerprint = fingerprint
          throw new Error('independent IP conflicts with Gluetun')
        }
        this.allowedIp(role, ip)
        let country = evidence.country
        if (!evidence.complete) {
          if (state.exit?.exitIp === ip && state.exit.version === fingerprint && this.usable(role))
            country = this.country(role, state.exit.country, observation.countries)
          else {
            state.exit = undefined
            const data = JSON.parse(await this.lookup(role, 'ifconfig')) as {
              ip?: unknown
              country?: unknown
              country_iso?: unknown
            }
            if (!data || data.ip !== ip || typeof data.country !== 'string' || typeof data.country_iso !== 'string')
              throw new Error('independent metadata is malformed or has a different exit')
            country = this.country(role, data.country, observation.countries)
            if (
              country.code !== data.country_iso.toLowerCase() ||
              (evidence.country && evidence.country.code !== country.code)
            )
              throw new Error('independent country conflicts with tunnel evidence')
          }
        }
        await this.sample(role)
        this.shutdown.signal.throwIfAborted()
        if (generation !== state.generation || fingerprint !== state.fingerprint)
          throw new Error('tunnel changed during verification')
        const result: Exit = {
          healthy: true,
          exitIp: ip,
          country: country!.name,
          countryCode: country!.code,
          source: evidence.complete ? 'gluetun' : 'recovered',
          verifiedAt: this.now(),
          version: fingerprint,
        }
        retry.failures = 0
        retry.retryAt = 0
        await this.save()
        // Persistence is asynchronous too; do not publish across an intervening local observation.
        if (generation !== state.generation) throw new Error('tunnel changed before publication')
        state.contradictedFingerprint = undefined
        state.exit = result
        state.reason = null
        return this.status(role)
      } catch (error) {
        if (error instanceof UnusedLookup) {
          retry.retryAt = previousRetryAt
          await this.save()
          throw error
        }
        if (error instanceof VpnVerificationPending) {
          const deadline = this.now() + (error.retryAfterMs ?? this.timing.healthIntervalMs)
          retry.retryAt = Math.max(previousRetryAt, Math.min(Number.MAX_SAFE_INTEGER, deadline))
        } else {
          retry.retryAt = Math.max(retry.retryAt, this.now() + backoff)
          retry.failures = Math.min(20, retry.failures + 1)
        }
        state.reason = 'verification failed: ' + (error instanceof Error ? error.message : 'lookup unavailable')
        await this.save()
        throw this.unavailable(role)
      } finally {
        this.log(role)
        this.scheduleRevalidation(role)
      }
    })().finally(() => {
      state.waiters.clear()
      state.pending = undefined
    })
    return waitForLookup(state.pending)
  }

  async tick(): Promise<void> {
    await this.load()
    await Promise.all(
      roles.map(async (role) => {
        try {
          const observation = await this.sample(role)
          if (!this.evidence(role, observation).complete) await this.check(role)
        } catch {
          /* Cached diagnostics carry the failure; health sampling continues independently. */
        }
      }),
    )
  }

  async checkWithWait(role: VpnRole, waitMs: number, signal: AbortSignal) {
    const deadline = this.now() + waitMs
    const checkSignal = waitMs ? AbortSignal.any([signal, AbortSignal.timeout(waitMs)]) : signal
    for (;;) {
      try {
        const status = await this.check(role, true, checkSignal)
        const snapshot = this.snapshot(role)
        if (snapshot.exitIp !== status.exitIp || snapshot.verifiedAt === null || snapshot.failureReason)
          throw this.unavailable(role)
        // A successful explicit check is verified even when cacheMs disables subsequent reuse.
        return { ...snapshot, verified: true }
      } catch (error) {
        signal.throwIfAborted()
        if (checkSignal.aborted)
          throw new VpnVerificationPending(
            'VPN_UNAVAILABLE',
            'VPN verification timed out',
            503,
            this.unavailable(role).retryAfterMs,
          )
        const wait =
          error instanceof WorkerError && error.retryAfterMs ? error.retryAfterMs : this.timing.healthIntervalMs
        if (this.now() + wait >= deadline) throw error
        await delay(wait, undefined, { signal: checkSignal })
      }
    }
  }

  start() {
    this.timer ??= setInterval(() => {
      void this.tick().catch(() => undefined)
    }, this.timing.healthIntervalMs)
    this.timer.unref()
    void this.tick().catch(() => undefined)
  }

  async close() {
    clearInterval(this.timer)
    for (const role of roles) clearTimeout(this.states[role].revalidation)
    this.shutdown.abort()
    await Promise.allSettled(roles.map((role) => this.states[role].pending ?? Promise.resolve()))
  }
}
