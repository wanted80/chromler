import { crawlResultType } from './worker-client.ts'
import { MAX_DOCUMENT_BYTES } from './document-transfer.ts'
import { createServer, type IncomingMessage } from 'node:http'
import { fileURLToPath } from 'node:url'
import type { Page } from 'puppeteer'

import {
  createChromlerSession,
  type CrawlResult,
  CrawlContentError,
  CrawlHttpError,
  getCliVersion,
} from './chromler.ts'
import { boundedSnapshot, CrawlDiagnostics } from './diagnostics.ts'
import { ConfigurationError, isPublicHttpsOrigin, loadRuntimeConfig } from './runtime-config.ts'
import { VpnMetadataCoordinator } from './vpn-metadata.ts'
import { createMetadataTransport } from './vpn-metadata-transport.ts'
import { getBrowserProfileCountry } from './browser-profiles/countries.ts'
import { type BrowserVpnExit } from './vpn-metadata.ts'
import { createHttpVpnStatusServer, type HttpVpnStatus } from './http-vpn-status.ts'
import { getAutomaticBrowserProfile, type AutomaticBrowserOs } from './browser-profiles/automatic.ts'
import type { BrowserFingerprintProfile } from './browser-profiles/profiles.ts'
import {
  requestDefaults,
  browserTimingDefaults,
  recoveryDefaults,
  httpTimingDefaults,
  httpStatusDefaults,
  verificationDefaults,
  type RecoverySettings,
} from './operational-settings.ts'
import { VpnRecovery, createTunnelControl, createTunnelStatus } from './vpn-recovery.ts'
import { canRetry } from './navigation.ts'
import { abortable, deadlineError } from './deadline.ts'
import { SitePolicy, WorkerError } from './worker-policy.ts'

import { BrowserUpdates } from './browser-updates.ts'
import { checkBrowserCompatibility } from './browser-compatibility.ts'
import { createOperatorServer } from './operator.ts'
import { runBrowserDiagnostic } from './internal/browser-diagnostics.ts'
import {
  type CrawlProgress,
  crawlFailureContext,
  originalErrorDetails,
  publicErrorMessage,
  rememberCrawlFailure,
} from './crawl-failure.ts'

type Session = Awaited<ReturnType<typeof createChromlerSession>>
type CrawlJob = {
  url: string
  allowedOrigins: ReadonlySet<string>
  extraBlockStatuses: ReadonlySet<number>
  expectedSelector?: string
  responseType?: 'json'
  timeoutMs: number
  onPageReady?: (page: Page, targetUrl: string) => Promise<void>
}
type FailedAttempt = {
  phase: string
  elapsedMs: number
  upstreamStatus?: number
  cfRay?: string
  retryAfterMs?: number
}
type SuccessfulCrawl = {
  finishedAt: number
  elapsedMs: number
  waitingMs: number
  headersMs?: number
  upstreamStatus: number
  failedAttempts: Omit<FailedAttempt, 'cfRay'>[]
}
const MAX_REPORTED_FAILED_ATTEMPTS = 16
type QueueEntry = {
  job: CrawlJob
  failedAttempts?: FailedAttempt[]
  onDeadline?: (error: WorkerError) => void
  signal: AbortSignal
  deadline: number
  queueRemainingMs: number
  acceptedAt: number
  queuedAt: number
  waitingMs: number
  accountedAt: number
  attempts: number
  done: boolean
  waitUntil: number
  waitingOrigins: Set<string>
  resolve: (result: CrawlResult) => void
  reject: (error: unknown) => void
}

export type WorkerOptions = Partial<typeof requestDefaults> & {
  diagnostics?: { enabled: boolean; pollIntervalMs: number; demandRetentionMs?: number }
  checkVpn: (fresh?: boolean, signal?: AbortSignal) => Promise<BrowserVpnExit>
  httpStatus?: () => Promise<HttpVpnStatus>
  metadataStatus?: () => unknown
  http?: Partial<typeof httpTimingDefaults>
  browser?: Partial<typeof browserTimingDefaults> & { headless?: boolean; softwareRendering?: boolean }
  httpStatusTiming?: typeof httpStatusDefaults
  exitVerification?: Partial<typeof verificationDefaults>
  vpnRotation?: RecoverySettings
  tunnelHealthy?: (signal: AbortSignal) => Promise<boolean>
  reconnect?: (signal: AbortSignal) => Promise<void>
  stopTunnel?: (signal: AbortSignal) => Promise<void>
  tunnelStopped?: (signal: AbortSignal) => Promise<boolean>
  onRecovery?: () => Promise<void>
  maintenanceStatus?: () => unknown
  browserOs?: AutomaticBrowserOs
  statePath?: string
  minIntervalMs?: number
  maxQueue?: number
  queueTimeoutMs?: number
  maxJobsPerBrowser?: number
  createSession?: (
    profile: BrowserFingerprintProfile,
    diagnostics?: CrawlDiagnostics,
    remainingMs?: number,
  ) => Promise<Session>
}

function serializeError(
  error: unknown,
  policy: SitePolicy,
  extraBlockStatuses?: ReadonlySet<number>,
): {
  status: number
  error: {
    code: string
    message: string
    retryAfterMs: number | null
    upstreamStatus?: number
    upstreamStatusText?: string
    cfRay?: string
    phase?: string
    originalError?: ReturnType<typeof originalErrorDetails>
  }
} {
  const context = crawlFailureContext(error)
  const details = {
    ...context,
    ...(context.upstreamStatusText !== undefined
      ? { upstreamStatusText: publicErrorMessage(context.upstreamStatusText) }
      : {}),
  }
  if (error instanceof WorkerError)
    return {
      status: error.status,
      error: { ...details, code: error.code, message: error.message, retryAfterMs: error.retryAfterMs },
    }
  if (error instanceof CrawlContentError)
    return {
      status: 422,
      error: {
        ...details,
        code: error.code,
        message: error.message,
        retryAfterMs: policy.responseDelay(error),
      },
    }
  if (error instanceof CrawlHttpError)
    return {
      status: 502,
      error: {
        ...details,
        code:
          error.status === 403 || extraBlockStatuses?.has(error.status)
            ? 'SITE_BLOCKED'
            : error.status === 429
              ? 'SITE_RATE_LIMITED'
              : 'UPSTREAM_HTTP_ERROR',
        message: publicErrorMessage(error.message),
        upstreamStatus: error.status,
        upstreamStatusText: publicErrorMessage(error.statusText),
        retryAfterMs: policy.responseDelay(error),
      },
    }
  const originalError = originalErrorDetails(error)
  return {
    status: 502,
    error: {
      ...details,
      code: 'CRAWL_FAILED',
      message: originalError?.message || 'The crawl failed or timed out; no direct-network fallback was attempted',
      retryAfterMs: null,
      ...(originalError ? { originalError } : {}),
    },
  }
}

function readJson(request: IncomingMessage): Promise<unknown> {
  return new Promise((resolve, reject) => {
    let size = 0
    const chunks: Buffer[] = []
    request.on('data', (chunk: Buffer) => {
      size += chunk.length
      if (size > 16384) {
        request.pause()
        reject(new WorkerError('INVALID_REQUEST', 'Request body exceeds 16 KiB', 413))
      } else chunks.push(chunk)
    })
    request.on('end', () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8')))
      } catch {
        reject(new WorkerError('INVALID_REQUEST', 'Request body must be JSON', 400))
      }
    })
    request.on('error', reject)
    request.on('aborted', () => reject(new WorkerError('CANCELLED', 'Client disconnected', 499)))
  })
}

export async function createWorker(options: WorkerOptions) {
  const timing = { ...requestDefaults, ...options }
  const httpTiming = { ...httpTimingDefaults, ...options.http }
  const verification = { ...verificationDefaults, ...options.exitVerification }
  const rotation = options.vpnRotation ?? recoveryDefaults
  const diagnostics = options.diagnostics?.enabled
    ? new CrawlDiagnostics(options.diagnostics.demandRetentionMs ?? options.diagnostics.pollIntervalMs * 3)
    : undefined
  const policy = new SitePolicy(
    options.statePath,
    options.minIntervalMs ?? 2000,
    timing.rateLimitCooldownMs,
    timing.challengeCooldownMs,
  )
  await policy.load()
  const queue: QueueEntry[] = []
  const shutdown = new AbortController()
  const maxQueue = options.maxQueue ?? 20
  const queueTimeoutMs = options.queueTimeoutMs ?? 60000
  let active = false
  let activeTask: Promise<void> | undefined
  let stopping = false
  let stateFailed = false
  let maintenance = false
  let maintenanceAbort: AbortController | undefined
  let maintenanceTask: Promise<unknown> | undefined
  let startingSession: Promise<Session> | undefined
  let session: Session | undefined
  let sessionProfileId: string | undefined
  let sessionExitIp: string | undefined
  let activeProfile: BrowserFingerprintProfile | undefined
  let lastExitIp: string | undefined
  let exitChecks = 0
  let verifiedExit: BrowserVpnExit | null = null
  let lastGuardCheckAt: number | null = null
  let readinessError: string | null = 'STARTING'
  let readinessFailure: WorkerError | undefined
  let browserReadinessFailure: ReturnType<typeof originalErrorDetails>
  let nextReadinessAt = 0
  let checking: Promise<void> | undefined
  let jobsOnBrowser = 0
  let completed = 0
  let lastSuccessfulCrawl: SuccessfulCrawl | null = null
  let failed = 0
  let browserStarts = 0
  let recoveryRequested = false
  const guard = (url: string, allowed: ReadonlySet<string>): string => {
    let target: URL
    try {
      target = new URL(url)
    } catch {
      throw new WorkerError('TARGET_NOT_ALLOWED', 'Target URL is invalid', 400)
    }
    if (!allowed.has(target.origin) || target.username || target.password)
      throw new WorkerError(
        'TARGET_NOT_ALLOWED',
        "Target or redirect origin is not in this request's allowedOrigins",
        400,
      )
    return target.origin
  }
  const profileStatus = () =>
    activeProfile
      ? {
          id: activeProfile.id,
          os: activeProfile.category.osFamily,
          locale: activeProfile.locale,
          timezone: activeProfile.timezoneId,
        }
      : null
  const checkVpn = async (fresh = false, signal?: AbortSignal) => {
    exitChecks += 1
    try {
      verifiedExit = await options.checkVpn(fresh, signal)
      if (lastExitIp !== verifiedExit.ip) browserReadinessFailure = undefined
      lastExitIp = verifiedExit.ip
      lastGuardCheckAt = Date.now()
      readinessError = null
      readinessFailure = undefined
      return verifiedExit
    } catch (error) {
      verifiedExit = null
      browserReadinessFailure = undefined
      lastGuardCheckAt = null
      readinessError = error instanceof WorkerError ? error.code : 'VPN_UNAVAILABLE'
      readinessFailure =
        error instanceof WorkerError ? error : new WorkerError('VPN_UNAVAILABLE', 'VPN verification is unavailable')
      if (readinessFailure.recoveryEligible && rotation.enabled) nextReadinessAt = 0
      throw error
    } finally {
      exitChecks -= 1
    }
  }
  const makeSession =
    options.createSession ??
    ((profile, observations, remainingMs = Infinity) =>
      createChromlerSession({
        retries: 0,
        diagnostics: observations,
        fingerprintProfile: profile,
        headless: options.browser?.headless,
        softwareRendering: options.browser?.softwareRendering,
        locale: profile.native ? profile.locale : undefined,
        timezone: profile.native ? profile.timezoneId : undefined,
        timing: {
          ...options.browser,
          launchTimeoutMs: Math.min(
            options.browser?.launchTimeoutMs ?? browserTimingDefaults.launchTimeoutMs,
            remainingMs,
          ),
          protocolTimeoutMs: Math.min(
            options.browser?.protocolTimeoutMs ?? browserTimingDefaults.protocolTimeoutMs,
            remainingMs,
          ),
        },
      }))
  const recycle = async () => {
    await startingSession?.catch(() => undefined)
    const previous = session
    session = undefined
    sessionProfileId = undefined
    sessionExitIp = undefined
    activeProfile = undefined
    await previous?.close()
  }
  const ensureSession = async (exit: BrowserVpnExit, deadline = Infinity): Promise<Session> => {
    if (startingSession) {
      try {
        await startingSession
      } catch (error) {
        if (!(error instanceof WorkerError && error.code === 'CRAWL_DEADLINE_EXCEEDED' && Date.now() < deadline))
          throw error
      }
      // A shared launch can belong to another exit or a request whose deadline expired.
      return ensureSession(exit, deadline)
    }
    const profile = getAutomaticBrowserProfile(exit.country.code, options.browserOs)
    if (
      session?.connected() &&
      sessionExitIp === exit.ip &&
      sessionProfileId === profile.id &&
      jobsOnBrowser < (options.maxJobsPerBrowser ?? 100)
    )
      return session
    startingSession = (async () => {
      const previous = session
      session = undefined
      sessionProfileId = undefined
      sessionExitIp = undefined
      activeProfile = undefined
      await previous?.close()
      if (Date.now() >= deadline) throw deadlineError()
      const created = await makeSession(profile, diagnostics, Math.max(1, deadline - Date.now()))
      browserReadinessFailure = undefined
      session = created
      sessionProfileId = profile.id
      sessionExitIp = exit.ip
      activeProfile = created.profile?.() ?? profile
      jobsOnBrowser = 0
      browserStarts += 1
      return created
    })().finally(() => {
      startingSession = undefined
    })
    return startingSession
  }
  const tunnelHealthy =
    options.tunnelHealthy ??
    (async (signal: AbortSignal) => {
      try {
        const response = await fetch('http://127.0.0.1:9999/', {
          signal: AbortSignal.any([signal, AbortSignal.timeout(verification.healthTimeoutMs)]),
          redirect: 'error',
        })
        await response.body?.cancel()
        return response.ok
      } catch {
        return false
      }
    })
  const recovery = new VpnRecovery(rotation, options.statePath ? options.statePath + '.recovery' : undefined, {
    policy,
    healthy: tunnelHealthy,
    reconnect: options.reconnect ?? createTunnelControl(rotation.controlTimeoutMs),
    stop: options.stopTunnel ?? createTunnelControl(rotation.controlTimeoutMs, undefined, undefined, 'stopped'),
    stopped:
      options.tunnelStopped ??
      (async (signal) => (await createTunnelStatus(rotation.controlTimeoutMs)(signal)) === 'stopped'),
    verify: (signal) => checkVpn(true, signal),
    signal: shutdown.signal,
    recycled: async (exit, signal) => {
      await recycle()
      signal.throwIfAborted()
      await ensureSession(exit, recovery.snapshot(0).deadline ?? Infinity)
      signal.throwIfAborted()
    },
  })
  await recovery.load()
  const originFailure = (origin: string, now = Date.now()) => {
    const error = recovery.originFailure(origin, now)
    if (!error) return undefined
    return new WorkerError(
      error.code,
      error.message,
      error.status,
      Math.max(error.retryAfterMs ?? 0, policy.waitMs(origin, now)),
    )
  }
  const assertOriginAvailable = (origin: string) => {
    const error = originFailure(origin)
    if (error) throw error
  }
  const beginRecovery = async (origin?: string, ip?: string) => {
    recoveryRequested = true
    try {
      maintenanceAbort?.abort(new WorkerError('VPN_RECOVERING', 'VPN recovery has priority over maintenance'))
      await options.onRecovery?.()
      await maintenanceTask?.catch(() => undefined)
      await recovery.request(origin, ip)
    } finally {
      recoveryRequested = false
    }
  }
  const blocked = () =>
    stateFailed || stopping || maintenance || recoveryRequested || recovery.blocked || !verifiedExit || !!readinessError
  const eligible = (entry: QueueEntry, now: number) =>
    !blocked() &&
    !checking &&
    exitChecks === 0 &&
    entry.waitUntil <= now &&
    [...entry.waitingOrigins].every((origin) => policy.waitMs(origin, now) === 0)
  const account = (now: number) => {
    for (const entry of queue) {
      if (eligible(entry, entry.accountedAt)) entry.queueRemainingMs -= now - entry.accountedAt
      entry.accountedAt = now
    }
  }
  const queueAgain = (entry: QueueEntry) => {
    entry.onDeadline = undefined
    entry.queuedAt = performance.now()
    entry.accountedAt = Date.now()
    queue.push(entry)
  }
  const deadlineFailure = (entry: QueueEntry) => {
    const waitMs = Math.max(0, ...[...entry.waitingOrigins].map((origin) => policy.waitMs(origin)))
    const error = deadlineError(waitMs || null)
    if (entry.onDeadline) entry.onDeadline(error)
    else if (
      !waitMs &&
      entry.waitUntil <= Date.now() &&
      !active &&
      !maintenance &&
      !recovery.blocked &&
      verifiedExit &&
      !session?.connected() &&
      (browserReadinessFailure || startingSession)
    ) {
      rememberCrawlFailure(error, { phase: 'browser-readiness', originalError: browserReadinessFailure })
    }
    return error
  }
  const recordFailure = async (origins: Set<string>, error?: unknown) => {
    try {
      for (const origin of origins) await policy.record(origin, error)
    } catch {
      stateFailed = true
      throw new WorkerError('STATE_UNAVAILABLE', 'Site policy could not be persisted; further jobs are stopped')
    }
  }
  const attempt = async (entry: QueueEntry): Promise<void> => {
    const started = performance.now()
    entry.waitingMs += started - entry.queuedAt
    const progress: CrawlProgress = { phase: 'vpn-check' }
    let observation: FailedAttempt | undefined
    const recordAttempt = () => {
      if (observation) return observation
      observation = {
        phase: progress.phase,
        elapsedMs: Math.round(performance.now() - started),
        ...(progress.upstreamStatus === undefined ? {} : { upstreamStatus: progress.upstreamStatus }),
        ...(progress.cfRay ? { cfRay: progress.cfRay } : {}),
      }
      const history = entry.failedAttempts
      if (history) {
        if (history.length === MAX_REPORTED_FAILED_ATTEMPTS) history.shift()
        history.push(observation)
      }
      return observation
    }
    // The HTTP deadline may fire while Chromium is still reading or closing the page.
    entry.onDeadline = (error) => {
      rememberCrawlFailure(error, progress)
      recordAttempt()
    }
    const origin = new URL(entry.job.url).origin
    const visited = new Set([origin])
    const attemptEnd = new AbortController()
    const signal = AbortSignal.any([entry.signal, shutdown.signal, attemptEnd.signal])
    const resourcePolicies = new Set<Promise<void>>()
    let attemptIp: string | undefined
    try {
      signal.throwIfAborted()
      assertOriginAvailable(origin)
      diagnostics?.begin(entry.job.url)
      diagnostics?.setPhase(progress.phase)
      const exit = await abortable(checkVpn(false, signal), signal).catch((error: unknown) => {
        throw rememberCrawlFailure(error, { phase: 'vpn-check' })
      })
      if (recovery.rejected(origin, exit.ip)) {
        throw new WorkerError('VPN_EXIT_REJECTED', 'This origin has rejected the current browser exit')
      }
      signal.throwIfAborted()
      entry.attempts += 1
      progress.phase = 'browser-readiness'
      diagnostics?.setPhase(progress.phase)
      const browser = await abortable(ensureSession(exit, entry.deadline), signal).catch((error: unknown) => {
        throw rememberCrawlFailure(error, { phase: 'browser-readiness' })
      })
      signal.throwIfAborted()
      const navigationGuard = async (url: string) => {
        const reached = guard(url, entry.job.allowedOrigins)
        signal.throwIfAborted()
        assertOriginAvailable(reached)
        const waitMs = policy.waitMs(reached)
        if (waitMs) {
          entry.waitingOrigins.add(reached)
          throw new WorkerError('SITE_COOLDOWN', 'A permitted redirect origin is cooling down', 429, waitMs)
        }
        if (recovery.rejected(reached, exit.ip)) {
          throw new WorkerError('VPN_EXIT_REJECTED', 'This origin has rejected the current browser exit')
        }
        visited.add(reached)
      }
      jobsOnBrowser += 1
      const attemptDeadline = Math.min(entry.deadline, Date.now() + entry.job.timeoutMs + timing.processingAllowanceMs)
      const attemptSignal = AbortSignal.any([signal, AbortSignal.timeout(Math.max(1, attemptDeadline - Date.now()))])
      progress.phase = 'browser-crawl'
      // Operator verification can change the worker-wide exit while this page is closing.
      attemptIp = exit.ip
      const result = await browser.crawl(entry.job.url, {
        progress,
        navigationGuard,
        onPageReady: entry.job.onPageReady,
        requestGuard: (url) => {
          try {
            const resource = new URL(url).origin
            assertOriginAvailable(resource)
            if (recovery.rejected(resource, exit.ip)) return false
            policy.assertAvailable(resource)
          } catch (error) {
            if (error instanceof WorkerError && ['SITE_COOLDOWN', 'SITE_VPN_RECOVERY_EXHAUSTED'].includes(error.code))
              return false
            throw error
          }
          return true
        },
        onRetryAfter: async (source, destination, waitMs, mainDocument) => {
          const origins = new Set([new URL(source).origin])
          const next = destination ? new URL(destination) : null
          if (
            next &&
            ['http:', 'https:'].includes(next.protocol) &&
            (!mainDocument || entry.job.allowedOrigins.has(next.origin))
          )
            origins.add(next.origin)
          if (mainDocument) {
            origins.add(origin)
            for (const reached of origins) entry.waitingOrigins.add(reached)
          }
          try {
            await policy.cooldown(origins, waitMs, destination ? 'redirect-retry-after' : 'server-cooldown')
          } catch {
            stateFailed = true
            throw new WorkerError('STATE_UNAVAILABLE', 'Server cooldown could not be persisted')
          }
          if (!destination) return
          if (mainDocument) guard(destination, entry.job.allowedOrigins)
          if (mainDocument && waitMs >= Math.min(entry.job.timeoutMs, attemptDeadline - Date.now()))
            throw new WorkerError('SITE_COOLDOWN', 'Redirect requires a longer wait', 429, waitMs)
        },
        onResourceError: (error) => {
          // SitePolicy serializes writes; retain every result before completing this crawl.
          const recorded = policy.record(new URL(error.url).origin, error)
          resourcePolicies.add(recorded)
          return recorded
        },
        expectedSelector: entry.job.expectedSelector,
        responseType: entry.job.responseType,
        pageLoadTimeoutMs: Math.max(1, Math.min(entry.job.timeoutMs, entry.deadline - Date.now())),
        signal: attemptSignal,
        deadlineMs: attemptDeadline,
      })
      progress.phase = 'result-processing'
      progress.upstreamStatus = result.status
      await Promise.all(resourcePolicies)
      if (Buffer.byteLength(result.content, result.encoding ?? 'utf8') > MAX_DOCUMENT_BYTES)
        throw new WorkerError('CONTENT_TOO_LARGE', 'Response content exceeds 5 MiB', 422)
      await recordFailure(visited)
      entry.signal.throwIfAborted()
      await recovery.recordSuccess(visited)
      if (diagnostics?.active)
        diagnostics.finish(
          { code: 'OK', upstreamStatus: result.status },
          {
            name: result.browserRuntimeInfo.name,
            version: result.browserRuntimeInfo.version,
            profile: result.browserFingerprintProfile.id,
          },
        )
      else diagnostics?.finishIdle()
      if (!entry.done && entry.failedAttempts) {
        lastSuccessfulCrawl = {
          finishedAt: Date.now(),
          elapsedMs: Math.round(performance.now() - entry.acceptedAt),
          waitingMs: Math.round(entry.waitingMs),
          headersMs: progress.headersMs,
          upstreamStatus: result.status,
          failedAttempts: entry.failedAttempts.map(({ phase, elapsedMs, upstreamStatus, retryAfterMs }) => ({
            phase,
            elapsedMs,
            upstreamStatus,
            retryAfterMs,
          })),
        }
      }
      entry.resolve(result)
    } catch (caught) {
      const outcome = serializeError(caught, policy, entry.job.extraBlockStatuses).error
      progress.phase = outcome.phase ?? progress.phase
      if (outcome.upstreamStatus !== undefined) progress.upstreamStatus = outcome.upstreamStatus
      const failedAttempt = recordAttempt()
      if (outcome.retryAfterMs !== null) failedAttempt.retryAfterMs = outcome.retryAfterMs
      if (caught instanceof WorkerError && caught.code === 'STATE_UNAVAILABLE') stateFailed = true
      let error: unknown = entry.signal.aborted ? entry.signal.reason : caught
      try {
        await Promise.all(resourcePolicies)
      } catch {
        stateFailed = true
        error = new WorkerError('STATE_UNAVAILABLE', 'Resource cooldown could not be persisted')
      }
      if (caught instanceof CrawlHttpError || caught instanceof CrawlContentError)
        visited.add(new URL(caught.url).origin)
      // The client's cancellation does not erase an already observed upstream cooldown.
      await recordFailure(visited, caught)
      // Preserve the failed phase before a retry replaces the current observation.
      if (diagnostics?.active) {
        const code =
          error === caught ? outcome.code : serializeError(error, policy, entry.job.extraBlockStatuses).error.code
        diagnostics.finish({ code, ...failedAttempt })
      } else diagnostics?.finishIdle()
      const rotate =
        caught instanceof CrawlHttpError &&
        !caught.incomplete &&
        rotation.enabled &&
        entry.job.allowedOrigins.has(new URL(caught.url).origin) &&
        entry.job.extraBlockStatuses.has(caught.status)
      if (rotate && caught instanceof CrawlHttpError && attemptIp && !stateFailed && !stopping) {
        const cooldown = Math.max(rotation.cooldownMs, caught.retryAfterMs ?? 0)
        try {
          await policy.cooldown(visited, cooldown, 'configured-recovery')
          for (const reached of visited) entry.waitingOrigins.add(reached)
        } catch {
          stateFailed = true
          throw new WorkerError('STATE_UNAVAILABLE', 'Configured recovery cooldown could not be persisted')
        }
        try {
          await recovery.recordDenial(new URL(caught.url).origin)
        } catch (failure) {
          if (failure instanceof WorkerError && failure.code === 'STATE_UNAVAILABLE') stateFailed = true
          entry.reject(originFailure(new URL(caught.url).origin) ?? failure)
          return
        }
        if (!entry.signal.aborted && entry.attempts < timing.maxNavigationAttempts) queueAgain(entry)
        else entry.reject(error)
        try {
          await beginRecovery(new URL(caught.url).origin, attemptIp)
        } catch (failure) {
          if (failure instanceof WorkerError && failure.code === 'STATE_UNAVAILABLE') stateFailed = true
          entry.reject(originFailure(new URL(caught.url).origin) ?? failure)
        }
        return
      }
      if (!entry.signal.aborted && !stateFailed && !stopping) {
        if (
          error instanceof WorkerError &&
          error.code === 'SITE_COOLDOWN' &&
          entry.attempts < timing.maxNavigationAttempts
        ) {
          entry.waitUntil = Date.now() + (error.retryAfterMs ?? 0)
          queueAgain(entry)
          return
        }
        if (error instanceof WorkerError && error.recoveryEligible && rotation.enabled) {
          queueAgain(entry)
          await beginRecovery(undefined, lastExitIp)
          return
        }
        const retryAt =
          Date.now() +
          Math.max(
            options.browser?.retryDelayMs ?? browserTimingDefaults.retryDelayMs,
            error instanceof CrawlHttpError ? (error.retryAfterMs ?? 0) : 0,
          )
        if (
          entry.attempts < timing.maxNavigationAttempts &&
          (!(error instanceof CrawlHttpError) || retryAt < entry.deadline) &&
          canRetry(error, options.browser?.maxRetryDelayMs) &&
          !(error instanceof CrawlHttpError && entry.job.extraBlockStatuses.has(error.status))
        ) {
          entry.waitUntil = retryAt
          queueAgain(entry)
          return
        }
      }
      entry.reject(error)
    } finally {
      entry.onDeadline = undefined
      attemptEnd.abort()
    }
  }
  const refresh = (): void => {
    checking ??= (async () => {
      if (recovery.blocked) {
        await recovery.resume()
        return
      }
      let exit: BrowserVpnExit
      try {
        exit = await checkVpn()
      } catch (error) {
        if (error instanceof WorkerError && error.recoveryEligible && rotation.enabled)
          await beginRecovery(undefined, lastExitIp)
        else if (error instanceof WorkerError && error.retryAfterMs) nextReadinessAt = Date.now() + error.retryAfterMs
        return
      }
      // A queued retry owns its replacement launch and its attempt budget.
      if (active || maintenance || stopping || queue.some((entry) => entry.attempts > 0)) return
      try {
        await ensureSession(exit)
      } catch (error) {
        browserReadinessFailure = originalErrorDetails(error)
        readinessError = 'BROWSER_UNAVAILABLE'
      }
    })()
      .catch(() => {
        readinessError = 'STATE_UNAVAILABLE'
        stateFailed = true
      })
      .finally(() => {
        nextReadinessAt = Math.max(nextReadinessAt, Date.now() + verification.statusIntervalMs)
        checking = undefined
      })
  }
  const drain = async (): Promise<void> => {
    const now = Date.now()
    account(now)
    const terminalReadiness =
      !checking &&
      !maintenance &&
      !recoveryRequested &&
      !recovery.blocked &&
      !(readinessFailure?.recoveryEligible && rotation.enabled) &&
      !verifiedExit &&
      now < nextReadinessAt
        ? readinessFailure
        : undefined
    for (const entry of queue.slice()) {
      const siteFailure = [...entry.waitingOrigins].map((origin) => originFailure(origin, now)).find(Boolean)
      const error: unknown = stateFailed
        ? new WorkerError('STATE_UNAVAILABLE', 'Persistent policy or recovery state is unavailable')
        : entry.signal.aborted
          ? (entry.signal.reason as unknown)
          : siteFailure
            ? siteFailure
            : now >= entry.deadline
              ? deadlineFailure(entry)
              : terminalReadiness
                ? terminalReadiness
                : entry.queueRemainingMs <= 0
                  ? new WorkerError('QUEUE_TIMEOUT', 'The ordinary queue wait budget was exhausted')
                  : undefined
      if (entry.done) {
        queue.splice(queue.indexOf(entry), 1)
        continue
      }
      if (error) {
        queue.splice(queue.indexOf(entry), 1)
        entry.reject(error)
      }
    }
    if (active || stopping || stateFailed || maintenance) return
    if (now >= nextReadinessAt || recovery.blocked) {
      if (!checking && (recovery.snapshot(0).retryAt ?? 0) <= now) refresh()
    }
    if (checking || blocked()) return
    const index = queue.findIndex((entry) => eligible(entry, now))
    if (index < 0) return
    const entry = queue.splice(index, 1)[0]
    active = true
    try {
      activeTask = attempt(entry)
      await activeTask
    } catch (error) {
      if (error instanceof WorkerError && error.code === 'STATE_UNAVAILABLE') stateFailed = true
      entry.reject(error)
    } finally {
      activeTask = undefined
      active = false
    }
  }
  const submit = (job: CrawlJob, cancellation: AbortSignal, failedAttempts?: FailedAttempt[]): Promise<CrawlResult> => {
    cancellation.throwIfAborted()
    guard(job.url, job.allowedOrigins)
    if (stopping || stateFailed) throw new WorkerError('WORKER_UNAVAILABLE', 'The worker is not accepting jobs')
    assertOriginAvailable(new URL(job.url).origin)
    if (queue.length >= maxQueue)
      throw new WorkerError('QUEUE_FULL', 'The crawl queue is full', 503, timing.queueFullRetryMs)
    if (readinessError && !recovery.blocked && !maintenance) nextReadinessAt = 0
    return new Promise((resolve, reject) => {
      const deadline = Date.now() + timing.crawlDeadlineMs
      const expiry = new AbortController()
      const signal = AbortSignal.any([cancellation, shutdown.signal, expiry.signal])
      const timer = setTimeout(() => expiry.abort(deadlineFailure(entry)), timing.crawlDeadlineMs)
      const cleanup = () => {
        clearTimeout(timer)
        signal.removeEventListener('abort', cancel)
      }
      const acceptedAt = performance.now()
      const entry: QueueEntry = {
        job,
        failedAttempts,
        signal,
        deadline,
        queueRemainingMs: queueTimeoutMs,
        acceptedAt,
        queuedAt: acceptedAt,
        waitingMs: 0,
        accountedAt: Date.now(),
        attempts: 0,
        waitUntil: 0,
        done: false,
        waitingOrigins: new Set([new URL(job.url).origin]),
        resolve: (value) => {
          if (entry.done) return
          entry.done = true
          completed += 1
          cleanup()
          resolve(value)
        },
        reject: (error) => {
          if (entry.done) return
          entry.done = true
          failed += 1
          cleanup()
          reject(error)
        },
      }
      const cancel = () => {
        const index = queue.indexOf(entry)
        if (index >= 0) queue.splice(index, 1)
        entry.reject(signal.reason as unknown)
      }
      signal.addEventListener('abort', cancel, { once: true })
      queue.push(entry)
      if (signal.aborted) cancel()
      void drain().catch(entry.reject)
    })
  }
  const parseJob = (body: unknown): CrawlJob => {
    if (!body || typeof body !== 'object' || Array.isArray(body))
      throw new WorkerError('INVALID_REQUEST', 'Expected a JSON object', 400)
    const input = body as Record<string, unknown>
    if (
      Object.keys(input).some(
        (key) =>
          !['url', 'allowedOrigins', 'extraBlockStatuses', 'expectedSelector', 'responseType', 'timeoutMs'].includes(
            key,
          ),
      ) ||
      typeof input.url !== 'string' ||
      input.url.length > 8192
    ) {
      throw new WorkerError(
        'INVALID_REQUEST',
        'Only url, allowedOrigins, extraBlockStatuses, expectedSelector, responseType, and timeoutMs are accepted',
        400,
      )
    }
    if (
      !Array.isArray(input.allowedOrigins) ||
      input.allowedOrigins.length < 1 ||
      input.allowedOrigins.length > 100 ||
      !input.allowedOrigins.every(isPublicHttpsOrigin) ||
      new Set(input.allowedOrigins).size !== input.allowedOrigins.length
    ) {
      throw new WorkerError('INVALID_REQUEST', 'allowedOrigins must contain 1–100 unique public HTTPS origins', 400)
    }
    const extraBlockStatuses = input.extraBlockStatuses === undefined ? [] : input.extraBlockStatuses
    if (
      !Array.isArray(extraBlockStatuses) ||
      extraBlockStatuses.length > 100 ||
      !extraBlockStatuses.every(
        (status) => Number.isSafeInteger(status) && status >= 400 && status <= 599 && status !== 403 && status !== 429,
      ) ||
      new Set(extraBlockStatuses).size !== extraBlockStatuses.length
    ) {
      throw new WorkerError(
        'INVALID_REQUEST',
        'extraBlockStatuses must contain 0–100 unique integer statuses 400–599, excluding fixed 403 and 429',
        400,
      )
    }
    if (
      input.expectedSelector !== undefined &&
      (typeof input.expectedSelector !== 'string' ||
        !input.expectedSelector.trim() ||
        input.expectedSelector.length > 1024)
    ) {
      throw new WorkerError('INVALID_REQUEST', 'expectedSelector must be a nonempty CSS selector', 400)
    }
    if (input.responseType !== undefined && input.responseType !== 'json')
      throw new WorkerError('INVALID_REQUEST', 'responseType must be "json" when provided', 400)
    if (input.responseType === 'json' && input.expectedSelector !== undefined)
      throw new WorkerError('INVALID_REQUEST', 'JSON responses cannot use expectedSelector', 400)
    const timeoutMs = input.timeoutMs ?? timing.navigationTimeoutMs
    if (
      typeof timeoutMs !== 'number' ||
      !Number.isSafeInteger(timeoutMs) ||
      timeoutMs < 1000 ||
      timeoutMs > timing.maxRequestTimeoutMs
    ) {
      throw new WorkerError(
        'INVALID_REQUEST',
        'timeoutMs must be an integer between 1000 and ' + timing.maxRequestTimeoutMs,
        400,
      )
    }
    return {
      url: input.url,
      allowedOrigins: new Set(input.allowedOrigins),
      extraBlockStatuses: new Set(extraBlockStatuses as number[]),
      expectedSelector: input.expectedSelector,
      responseType: input.responseType,
      timeoutMs,
    }
  }
  const server = createServer((request, response) => {
    let job: CrawlJob | undefined
    const failedAttempts: FailedAttempt[] = []
    const cancellation = new AbortController()
    response.once('close', () => {
      if (!response.writableEnded) cancellation.abort(new WorkerError('CANCELLED', 'Client disconnected', 499))
    })
    response.setHeader('Content-Type', 'application/json; charset=utf-8')
    response.setHeader('Cache-Control', 'no-store')
    response.setHeader('X-Content-Type-Options', 'nosniff')
    const send = (status: number, data: unknown) => {
      if (response.destroyed) return
      response.writeHead(status)
      response.end(JSON.stringify(data))
    }
    void (async () => {
      // This private CLI service trusts local processes, not browser pages or public hostnames.
      if (
        !/^(?:localhost|127\.0\.0\.1|\[::1\])(?::\d{1,5})?$/i.test(request.headers.host ?? '') ||
        request.headers.origin !== undefined ||
        ['cross-site', 'same-site'].includes(request.headers['sec-fetch-site'] as string)
      ) {
        throw new WorkerError('LOCAL_CLIENT_REQUIRED', 'Use this service from a local server-side client', 403)
      }
      if (request.method === 'GET' && request.url === '/debug/snapshot' && diagnostics) {
        diagnostics.demand()
        if (!response.destroyed) {
          response.writeHead(200)
          response.end(
            boundedSnapshot({
              ...diagnostics.snapshot(),
              queue: {
                active,
                queued: queue.length,
                completed,
                failed,
                browserStarts,
                connected: session?.connected() ?? false,
              },
              sites: policy.snapshot(100),
              vpnMetadata: options.metadataStatus?.() ?? null,
              vpn: {
                independentlyVerifiedExit: verifiedExit?.ip ?? null,
                country: verifiedExit?.country.name ?? null,
                countryCode: verifiedExit?.country.code ?? null,
                lastGuardCheckAt,
              },
              browserProfile: profileStatus(),
            }),
          )
        }
        return
      }
      if (request.method === 'GET' && request.url === '/healthz') {
        if (stopping || stateFailed || blocked() || !session?.connected())
          throw readinessFailure ?? new WorkerError('WORKER_UNAVAILABLE', 'Worker is not healthy')
        send(200, { status: 'ok' })
        return
      }
      if (request.method === 'GET' && request.url === '/status') {
        send(200, {
          workerVersion: getCliVersion(),
          lastSuccessfulCrawl,
          ready: !stopping && !stateFailed && !blocked() && !!session?.connected(),
          readinessError,
          recovery: recovery.snapshot(),
          maintenance: options.maintenanceStatus?.() ?? { active: maintenance },
          vpnMetadata: options.metadataStatus?.() ?? null,
          browserVersion: session?.runtime?.().version ?? null,
          lastGuardCheckAt,
          exitIp: verifiedExit?.ip ?? null,
          country: verifiedExit?.country.name ?? null,
          countryCode: verifiedExit?.country.code ?? null,
          browserProfile: profileStatus(),
          active,
          queued: queue.length,
          completed,
          failed,
          browserStarts,
          sites: policy.snapshot(100),
          coolingSites: policy.coolingSiteCount(),
        })
        return
      }
      if (request.method !== 'POST' || request.url !== '/crawl')
        throw new WorkerError('NOT_FOUND', 'Unknown endpoint', 404)
      if (request.headers['content-type']?.split(';', 1)[0].trim().toLowerCase() !== 'application/json')
        throw new WorkerError('INVALID_REQUEST', 'Use application/json', 415)
      job = parseJob(await readJson(request))
      const started = performance.now()
      const result = await submit(job, cancellation.signal, failedAttempts)
      const wantsJson = (request.headers.accept ?? '')
        .split(',')
        .some((type) => type.split(';', 1)[0].trim().toLowerCase() === 'application/json')
      if (request.headers.accept === crawlResultType) {
        send(200, result)
      } else if (wantsJson) {
        send(200, {
          content: result.content,
          finalUrl: result.finalUrl,
          status: result.status,
          elapsedMs: Math.round(performance.now() - started),
          ...(result.encoding === 'base64' ? { encoding: result.encoding, contentType: result.contentType } : {}),
        })
      } else if (!response.destroyed) {
        response.writeHead(200, {
          'Content-Type': result.contentType ?? 'text/html; charset=utf-8',
          ...(result.encoding === 'base64' ? { 'Content-Disposition': 'attachment' } : {}),
          // Returning downloaded markup must not make it executable on the API's origin.
          'Content-Security-Policy': "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'",
        })
        response.end(result.encoding === 'base64' ? Buffer.from(result.content, 'base64') : result.content)
      }
    })().catch((error: unknown) => {
      const result = serializeError(error, policy, job?.extraBlockStatuses)
      if (result.error.retryAfterMs !== null)
        response.setHeader('Retry-After', Math.ceil(result.error.retryAfterMs / 1000))
      if (result.status === 413) response.setHeader('Connection', 'close')
      send(result.status, { error: { ...result.error, ...(failedAttempts.length ? { failedAttempts } : {}) } })
    })
  })
  server.maxConnections = maxQueue + 10
  server.requestTimeout = httpTiming.requestTimeoutMs
  server.headersTimeout = httpTiming.headersTimeoutMs
  server.keepAliveTimeout = httpTiming.keepAliveTimeoutMs
  const scheduler = setInterval(() => {
    void drain().catch(() => {
      stateFailed = true
    })
  }, timing.schedulerIntervalMs)
  scheduler.unref()
  // Listen promptly even when VPN verification is unavailable. Readiness is cached.
  refresh()
  const httpStatusServer = options.httpStatus
    ? createHttpVpnStatusServer(options.httpStatus, options.httpStatusTiming)
    : undefined
  return {
    server,
    httpStatusServer,
    recycle,
    activateBrowser: async (signal: AbortSignal) => {
      signal.throwIfAborted()
      await recycle()
      const exit = await checkVpn(false, signal)
      signal.throwIfAborted()
      await abortable(
        ensureSession(
          exit,
          Date.now() +
            Math.min(options.browser?.launchTimeoutMs ?? browserTimingDefaults.launchTimeoutMs, timing.crawlDeadlineMs),
        ),
        signal,
      )
      signal.throwIfAborted()
    },
    submit,
    browserStatus: () => ({
      ready: !stopping && !stateFailed && !blocked() && !!session?.connected(),
      browserVersion: session?.runtime?.().version ?? null,
      browserProfile: profileStatus(),
      recovery: recovery.snapshot(),
    }),
    isBusy: () => active || queue.length > 0,
    isRecovering: () => recoveryRequested || recovery.blocked,
    verify: (signal?: AbortSignal) => checkVpn(true, signal),
    runMaintenance: async <T>(
      operation: (signal: AbortSignal) => Promise<T>,
      timeoutMs: number,
      external: AbortSignal,
      drainTimeoutMs = timeoutMs,
    ): Promise<T> => {
      if (maintenance || recoveryRequested || recovery.blocked || stopping)
        throw new WorkerError('MAINTENANCE_BUSY', 'Browser coordinator is busy')
      maintenance = true
      maintenanceAbort = new AbortController()
      const signal = AbortSignal.any([
        external,
        shutdown.signal,
        maintenanceAbort.signal,
        AbortSignal.timeout(timeoutMs),
      ])
      const task = (async () => {
        const drainSignal = AbortSignal.any([signal, AbortSignal.timeout(drainTimeoutMs)])
        if (activeTask)
          await abortable(
            activeTask.catch(() => undefined),
            drainSignal,
          )
        signal.throwIfAborted()
        return await operation(signal)
      })()
      maintenanceTask = task
      try {
        return await task
      } finally {
        maintenanceTask = undefined
        maintenanceAbort = undefined
        maintenance = false
      }
    },
    close: async () => {
      stopping = true
      clearInterval(scheduler)
      maintenanceAbort?.abort()
      diagnostics?.release()
      shutdown.abort()
      for (const entry of queue.splice(0)) entry.reject(new WorkerError('WORKER_STOPPING', 'Worker is stopping'))
      try {
        await Promise.allSettled([activeTask, checking, maintenanceTask])
        await startingSession?.catch(() => undefined)
        await recycle()
      } finally {
        await Promise.all(
          [server, httpStatusServer].map(async (listener) => {
            listener?.closeAllConnections()
            if (listener?.listening) await new Promise<void>((resolve) => listener.close(() => resolve()))
          }),
        )
      }
    },
  }
}

async function main(): Promise<void> {
  if (process.argv.length > 2)
    throw new ConfigurationError('Worker command-line arguments are not supported; use config.jsonc')
  const config = await loadRuntimeConfig()
  const { browser, exitVerification } = config.chromler
  const metadata = new VpnMetadataCoordinator({
    ...createMetadataTransport(config),
    path: config.chromler.statePath,
    timing: config.chromler.vpnMetadata,
    verification: exitVerification,
    log: console.log,
  })
  await metadata.load()
  metadata.start()
  let workerReady = false
  let selectedExecutable = browser.executablePath
  const updater = new BrowserUpdates(
    config.chromler.browserUpdates,
    browser.executablePath,
    {
      verify: (signal) => worker.verify(signal),
      busy: () => worker.isBusy(),
      recovering: () => worker.isRecovering(),
      maintenance: (action, timeout, signal) =>
        worker.runMaintenance(action, timeout, signal, config.chromler.browserUpdates.drainTimeoutMs),
      compatibility: async (installation, signal) => {
        const exit = await worker.verify(signal)
        await worker.recycle()
        signal.throwIfAborted()
        await checkBrowserCompatibility(installation.executablePath, config, exit, signal)
      },
      activate: async (installation, signal) => {
        selectedExecutable = installation.executablePath
        await worker.activateBrowser(signal)
      },
    },
    '/app/browsers',
    config.chromler.rateLimitCooldownMs,
  )
  await updater.load()
  selectedExecutable = updater.executablePath
  const control = await createOperatorServer(
    config.chromler.statePath + '.sock',
    config.chromler.http.controlTimeoutMs,
    async (command, signal) => {
      if (!workerReady) throw new WorkerError('WORKER_STARTING', 'Worker is still starting')
      if (command.command === 'status')
        return {
          ...updater.snapshot(),
          ...worker.browserStatus(),
          vpnMetadata: { browser: metadata.snapshot('browser'), http: metadata.snapshot('http') },
        }
      if (command.command === 'check-vpn')
        return metadata.checkWithWait(command.role ?? 'browser', command.waitMs ?? 0, signal)
      if (command.command === 'update')
        return updater.update(command.downloadOnly === true, command.outsideWindow === true, signal)
      if (command.command === 'rollback') return updater.rollback(command.outsideWindow === true, signal)
      return runBrowserDiagnostic(command.command, command.authorizedOrigins, worker, config, signal)
    },
    config.chromler.http,
  )
  const worker = await createWorker({
    ...config.chromler,
    diagnostics: config.debug,
    onRecovery: () => updater.interrupt(),
    maintenanceStatus: () => updater.snapshot(),
    browserOs: browser.os,
    httpStatus: async () => metadata.status('http'),
    httpStatusTiming: config.httpStatus,
    metadataStatus: () => ({ browser: metadata.snapshot('browser'), http: metadata.snapshot('http') }),
    checkVpn: async (fresh, signal) => {
      const exit = await metadata.check('browser', fresh, signal)
      return { ip: exit.exitIp, country: getBrowserProfileCountry(exit.countryCode)! }
    },
    createSession: (profile, diagnostics, remainingMs = Infinity) =>
      createChromlerSession({
        diagnostics,
        retries: 0,
        noSandbox: true,
        runtimeEnvironment: false,
        fingerprintProfile: profile,
        headless: browser.headless,
        softwareRendering: browser.softwareRendering,
        locale: profile.native ? profile.locale : undefined,
        timezone: profile.native ? profile.timezoneId : undefined,
        executablePath: selectedExecutable,
        timing: {
          ...browser,
          launchTimeoutMs: Math.min(browser.launchTimeoutMs, remainingMs),
          protocolTimeoutMs: Math.min(browser.protocolTimeoutMs, remainingMs),
        },
        blockedResourceTypes: browser.blockedResourceTypes,
        networkIdleTimeoutMs: browser.networkIdleTimeoutMs,
        maxContexts: browser.maxContexts,
      }),
  }).catch(async (error: unknown) => {
    await control.close()
    await metadata.close()
    await updater.close()
    throw error
  })
  workerReady = true
  updater.start()
  worker.server.listen(3000, '0.0.0.0', () =>
    console.log('Chromler worker listening on port 3000; serial queue and VPN checks enabled'),
  )
  worker.httpStatusServer?.listen(3002, '0.0.0.0', () => console.log('HTTP VPN status listening on port 3002'))
  const closeWorker = () => {
    const timer = setTimeout(() => process.exit(1), config.chromler.http.shutdownTimeoutMs)
    timer.unref()
    void updater
      .close()
      .then(() => control.close())
      .then(() => metadata.close())
      .then(() => worker.close())
      .finally(() => clearTimeout(timer))
      .catch(() => {
        console.error('Worker shutdown failed')
        process.exitCode = 1
      })
  }
  worker.server.on('error', () => {
    console.error('Worker server failed')
    process.exitCode = 1
    closeWorker()
  })
  worker.httpStatusServer?.on('error', () => {
    console.error('HTTP VPN status listener failed')
    process.exitCode = 1
    closeWorker()
  })
  for (const signal of ['SIGINT', 'SIGTERM'] as const) process.once(signal, closeWorker)
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  void main().catch((error: unknown) => {
    console.error(
      error instanceof ConfigurationError
        ? error.message
        : 'Worker startup failed; check VPN exit and state configuration',
    )
    process.exitCode = 1
  })
}
