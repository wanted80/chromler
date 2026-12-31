#!/usr/bin/env node

import { browserTimingDefaults } from './operational-settings.ts'
import { realpathSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

import { Browser, type BrowserContext, type HTTPRequest, Page, TimeoutError } from 'puppeteer'
import { launchChrome } from './browser-launch.ts'

import { navigateWithRetries, navigationFailure, parseRetryAfter, CrawlHttpError } from './navigation.ts'
export { CrawlHttpError } from './navigation.ts'
import { validatePageContent, CrawlContentError } from './content-validation.ts'
export { CrawlContentError } from './content-validation.ts'
import { type CrawlDiagnostics } from './diagnostics.ts'
import { crawl, type WorkerCrawlOptions } from './worker-client.ts'
export { crawl, type WorkerCrawlOptions } from './worker-client.ts'
import {
  recordMainResponse,
  publicErrorMessage,
  type CrawlProgress,
  crawlFailureContext,
  rememberCrawlFailure,
} from './crawl-failure.ts'
import { captureDocumentResponse } from './document-response.ts'
import { installJsonEncodingRules } from './json-encoding.ts'
import { resolveNativeProfile } from './browser-profiles/native.ts'

import {
  DEFAULT_WEBGL_RENDERER,
  DEFAULT_WEBGL_VENDOR,
  applyBrowserRuntimeEvasions,
  getBrowserWebGlProfile,
} from './browser-profiles/evasions.ts'
import {
  type BrowserFingerprintProfileCategory,
  type BrowserFingerprintProfile,
  type BrowserNavigatorProfile,
  type BrowserScreenProfile,
  type BrowserUserAgentMetadata,
  type BrowserUserAgentOverride,
  type BrowserUserAgentProfile,
  type BrowserWebGlProfile,
  type BrowserViewportProfile,
  type BrowserWindowProfile,
  DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  DEFAULT_BROWSER_FINGERPRINT_PROFILES,
  DEFAULT_VIEWPORT,
  getBrowserFingerprintProfileById,
  getBrowserUserAgentOverride,
  getDefaultBrowserFingerprintProfile,
  pickRandomBrowserFingerprintProfile,
} from './browser-profiles/profiles.ts'

export {
  DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  DEFAULT_BROWSER_FINGERPRINT_PROFILES,
  DEFAULT_VIEWPORT,
  DEFAULT_WEBGL_RENDERER,
  DEFAULT_WEBGL_VENDOR,
  getBrowserUserAgentOverride,
  getBrowserWebGlProfile,
  getBrowserFingerprintProfileById,
  getDefaultBrowserFingerprintProfile,
  pickRandomBrowserFingerprintProfile,
}

export type {
  BrowserFingerprintProfileCategory,
  BrowserFingerprintProfile,
  BrowserNavigatorProfile,
  BrowserScreenProfile,
  BrowserWebGlProfile,
  BrowserUserAgentMetadata,
  BrowserUserAgentOverride,
  BrowserUserAgentProfile,
  BrowserViewportProfile,
  BrowserViewportProfile as ViewportProfile,
  BrowserWindowProfile,
}

const rawCliArguments = process.argv.slice(2)

export type CrawlOptions = {
  headless: boolean
  softwareRendering: boolean
  timing: typeof browserTimingDefaults
  diagnostics?: CrawlDiagnostics
  executablePath?: string
  locale?: string
  timezone?: string
  runtimeEnvironment?: boolean
  maxContexts?: number
  signal?: AbortSignal
  deadlineMs?: number
  onPageReady?: (page: Page, targetUrl: string) => Promise<void>
  expectedSelector?: string
  responseType?: 'json'
  navigationGuard?: (url: string) => void | Promise<void>
  /** Return false to skip an embedded request without failing the main page. */
  requestGuard?: (url: string) => boolean | void | Promise<boolean | void>
  /** Persist a dependency's cooldown before its failed response is released. */
  onResourceError?: (error: CrawlHttpError | CrawlContentError) => void | Promise<void>
  onRetryAfter?: (source: string, destination: string | null, delayMs: number, mainDocument: boolean) => Promise<void>
  blockedResourceTypes: Set<string>
  browserFingerprintProfile: BrowserFingerprintProfile
  networkIdleTimeoutMs: number
  noSandbox: boolean
  pageLoadTimeoutMs: number
  proxyServer: string | null
  retries: number
}

export type CrawlRequestOptions = {
  headless?: boolean
  softwareRendering?: boolean
  timing?: Partial<typeof browserTimingDefaults>
  diagnostics?: CrawlDiagnostics
  executablePath?: string
  locale?: string
  timezone?: string
  runtimeEnvironment?: boolean
  maxContexts?: number
  networkIdleTimeoutMs?: number
  signal?: AbortSignal
  deadlineMs?: number
  onPageReady?: (page: Page, targetUrl: string) => Promise<void>
  expectedSelector?: string
  responseType?: 'json'
  navigationGuard?: (url: string) => void | Promise<void>
  requestGuard?: (url: string) => boolean | void | Promise<boolean | void>
  onResourceError?: (error: CrawlHttpError | CrawlContentError) => void | Promise<void>
  onRetryAfter?: (source: string, destination: string | null, delayMs: number, mainDocument: boolean) => Promise<void>
  blockedResourceTypes?: Iterable<string>
  fingerprintProfile?: BrowserFingerprintProfile
  fingerprintProfileId?: string
  noSandbox?: boolean
  pageLoadTimeoutMs?: number
  proxyServer?: string | null
  retries?: number
}

export type CrawlResult = {
  finalUrl: string
  status: number
  browserFingerprintProfile: BrowserFingerprintProfile
  browserRuntimeInfo: BrowserRuntimeInfo
  content: string
  targetUrl: string
  /** Direct image responses carry base64 content; HTML results retain their existing shape. */
  encoding?: 'base64'
  contentType?: string
}

export type ParsedCliArguments = {
  browserVersionRequested: boolean
  cliVersionRequested: boolean
  extraPositionals: string[]
  helpRequested: boolean
  optionArgs: string[]
  targetUrl: string | null
  unknownFlags: string[]
}

export type BrowserRuntimeInfo = {
  executablePath: string | null
  name: string
  version: string
  versionString: string
}

// x-release-please-start-version
const VERSION = '1.4.0'
// x-release-please-end

export const DEFAULT_BLOCKED_RESOURCE_TYPES = ['image', 'media']
export const DEFAULT_NETWORK_IDLE_TIMEOUT_MS = 5000
export const DEFAULT_BROWSER_LAUNCH_ARGS = [
  '--disable-blink-features=AutomationControlled',
  '--force-webrtc-ip-handling-policy=disable_non_proxied_udp',
]
export const SUPPORTED_PROXY_PROTOCOLS = new Set(['http:', 'https:', 'socks4:', 'socks5:'])

export const USAGE_TEXT = [
  'Usage: chromler <url> [--allow-origin=https://…] [--timeout=<ms>] [--expect-selector=<css>]',
  '       chromler --browser-version [--fingerprint-profile=<id|native|random>]',
  '',
  '  --allow-origin=<origin>    Permit an additional top-level redirect origin. Repeat as needed.',
  '  --timeout=<ms>             Request a worker navigation timeout.',
  '  --response-type=json      Return the original JSON document.',
  '  --expect-selector=<css>    Require matching HTML content.',
  '  --extra-block-status=<n>   Select an additional blocked status for this request.',
  '  --browser-version         Show the CLI version plus the real browser type/version in use.',
  '  -h, --help                Show this help message.',
  '  -v, --version             Show the installed CLI version.',
].join('\n')

export function isHelpFlag(value: string | undefined): boolean {
  return value === '-h' || value === '--help'
}

export function isVersionFlag(value: string | undefined): boolean {
  return value === '-v' || value === '--version'
}

export function isBrowserVersionFlag(value: string | undefined): boolean {
  return value === '--browser-version'
}

export function isChromlerOption(value: string): boolean {
  return (
    value.startsWith('--allow-origin=') ||
    value.startsWith('--extra-block-status=') ||
    value.startsWith('--timeout=') ||
    value.startsWith('--retries=') ||
    value.startsWith('--block-resources=') ||
    value.startsWith('--fingerprint-profile=') ||
    value.startsWith('--proxy=') ||
    value.startsWith('--response-type=') ||
    value.startsWith('--expect-selector=') ||
    value === '--no-sandbox'
  )
}

export function parseCliArguments(args: string[]): ParsedCliArguments {
  const parsedCliArguments: ParsedCliArguments = {
    browserVersionRequested: false,
    cliVersionRequested: false,
    extraPositionals: [],
    helpRequested: false,
    optionArgs: [],
    targetUrl: null,
    unknownFlags: [],
  }

  for (const arg of args) {
    if (isHelpFlag(arg)) {
      parsedCliArguments.helpRequested = true
      continue
    }

    if (isVersionFlag(arg)) {
      parsedCliArguments.cliVersionRequested = true
      continue
    }

    if (isBrowserVersionFlag(arg)) {
      parsedCliArguments.browserVersionRequested = true
      continue
    }

    if (isChromlerOption(arg)) {
      parsedCliArguments.optionArgs.push(arg)
      continue
    }

    if (arg.startsWith('-')) {
      parsedCliArguments.unknownFlags.push(arg)
      continue
    }

    if (!parsedCliArguments.targetUrl) {
      parsedCliArguments.targetUrl = arg
      continue
    }

    parsedCliArguments.extraPositionals.push(arg)
  }

  return parsedCliArguments
}

export function printUsage(): void {
  console.log(USAGE_TEXT)
}

export function getCliVersion(): string {
  return VERSION
}

export function formatCliRuntimeVersion(runtimeInfo: BrowserRuntimeInfo): string {
  return `${getCliVersion()} (${runtimeInfo.name} ${runtimeInfo.version})`
}

export function parsePositiveInteger(value: string | undefined, fallback: number): number {
  if (!value) {
    return fallback
  }

  const parsed = /^\d+$/.test(value) ? Number(value) : NaN
  return Number.isSafeInteger(parsed) ? parsed : fallback
}

export function parseProxyServer(value: string | undefined): string | null {
  if (!value) {
    return null
  }

  const trimmedValue = value.trim()
  if (!trimmedValue) {
    return null
  }

  let proxyUrl: URL

  try {
    proxyUrl = new URL(trimmedValue)
  } catch {
    throw new Error('Error: --proxy must be a valid URL such as socks5://127.0.0.1:1080')
  }

  if (!SUPPORTED_PROXY_PROTOCOLS.has(proxyUrl.protocol)) {
    throw new Error('Error: --proxy supports only http://, https://, socks4://, or socks5:// URLs')
  }

  if (!proxyUrl.hostname || (!proxyUrl.port && !['http:', 'https:'].includes(proxyUrl.protocol))) {
    throw new Error('Error: --proxy must include both hostname and port')
  }

  if (proxyUrl.username || proxyUrl.password) {
    throw new Error('Error: --proxy does not support embedded credentials; use a local authenticated proxy gateway')
  }

  if ((proxyUrl.pathname && proxyUrl.pathname !== '/') || proxyUrl.search || proxyUrl.hash) {
    throw new Error('Error: --proxy must not include a path, query, or fragment')
  }

  return proxyUrl.toString()
}

function normalizeBlockedResourceTypes(blockedResourceTypes: Iterable<string> | undefined): Set<string> {
  if (blockedResourceTypes === undefined) {
    return new Set(DEFAULT_BLOCKED_RESOURCE_TYPES)
  }

  const normalizedBlockedResourceTypes = new Set<string>()

  for (const blockedResourceType of blockedResourceTypes) {
    if (typeof blockedResourceType !== 'string') {
      throw new Error('Error: blockedResourceTypes entries must be strings')
    }

    const normalizedBlockedResourceType = blockedResourceType.trim()

    if (normalizedBlockedResourceType) {
      normalizedBlockedResourceTypes.add(normalizedBlockedResourceType)
    }
  }

  return normalizedBlockedResourceTypes
}

function parseOptionalNonNegativeInteger(value: number | undefined, label: string, fallback: number): number {
  if (value === undefined) {
    return fallback
  }

  if (!Number.isSafeInteger(value) || value < 0) {
    throw new Error(`Error: ${label} must be a non-negative integer`)
  }

  return value
}

function resolveBrowserFingerprintProfile(requestOptions: CrawlRequestOptions = {}): BrowserFingerprintProfile {
  if (requestOptions.fingerprintProfile && requestOptions.fingerprintProfileId) {
    throw new Error('Error: Use either fingerprintProfile or fingerprintProfileId, not both')
  }

  if (requestOptions.fingerprintProfile) {
    return requestOptions.fingerprintProfile
  }

  const fingerprintProfileId = (
    requestOptions.fingerprintProfileId ??
    (requestOptions.runtimeEnvironment === false ? undefined : process.env.CHROMLER_FINGERPRINT_PROFILE) ??
    DEFAULT_BROWSER_FINGERPRINT_PROFILE.id
  ).trim()

  if (fingerprintProfileId === 'random') {
    return pickRandomBrowserFingerprintProfile()
  }

  const fingerprintProfile = getBrowserFingerprintProfileById(fingerprintProfileId)

  if (!fingerprintProfile) {
    throw new Error(`Error: Unknown fingerprint profile id: ${fingerprintProfileId}`)
  }

  return fingerprintProfile
}

export function createCrawlOptions(requestOptions: CrawlRequestOptions = {}): CrawlOptions {
  const pageLoadTimeoutMs = parseOptionalNonNegativeInteger(
    requestOptions.pageLoadTimeoutMs,
    'pageLoadTimeoutMs',
    60000,
  )

  return {
    headless: requestOptions.headless ?? true,
    softwareRendering: requestOptions.softwareRendering ?? false,
    timing: { ...browserTimingDefaults, ...requestOptions.timing },
    diagnostics: requestOptions.diagnostics,
    executablePath: requestOptions.executablePath,
    locale: requestOptions.locale,
    timezone: requestOptions.timezone,
    runtimeEnvironment: requestOptions.runtimeEnvironment,
    maxContexts: requestOptions.maxContexts,
    signal: requestOptions.signal,
    deadlineMs: requestOptions.deadlineMs,
    onPageReady: requestOptions.onPageReady,
    expectedSelector: requestOptions.expectedSelector,
    responseType: requestOptions.responseType,
    navigationGuard: requestOptions.navigationGuard,
    requestGuard: requestOptions.requestGuard,
    onResourceError: requestOptions.onResourceError,
    onRetryAfter: requestOptions.onRetryAfter,
    blockedResourceTypes: normalizeBlockedResourceTypes(requestOptions.blockedResourceTypes),
    browserFingerprintProfile: resolveBrowserFingerprintProfile(requestOptions),
    networkIdleTimeoutMs: requestOptions.networkIdleTimeoutMs ?? getNetworkIdleTimeoutMs(pageLoadTimeoutMs),
    noSandbox:
      requestOptions.noSandbox ??
      (requestOptions.runtimeEnvironment !== false && process.env.CHROMLER_NO_SANDBOX === '1'),
    pageLoadTimeoutMs,
    proxyServer: parseProxyServer(requestOptions.proxyServer ?? undefined),
    retries: parseOptionalNonNegativeInteger(requestOptions.retries, 'retries', 1),
  }
}

export function parseArguments(args: string[]): CrawlOptions {
  let expectedSelector: string | undefined
  let blockedResourceTypes: string[] | undefined
  let fingerprintProfileId: string | undefined
  let noSandbox: boolean | undefined
  let pageLoadTimeoutMs = 60000
  let proxyServer: string | null | undefined
  let retries = 1

  for (const arg of args) {
    if (arg.startsWith('--expect-selector=')) {
      expectedSelector = arg.slice('--expect-selector='.length).trim()
      if (!expectedSelector) throw new Error('Error: --expect-selector must not be empty')
      continue
    }
    if (arg.startsWith('--timeout=')) {
      pageLoadTimeoutMs = parsePositiveInteger(arg.slice('--timeout='.length), NaN)
      continue
    }

    if (arg.startsWith('--retries=')) {
      retries = parsePositiveInteger(arg.slice('--retries='.length), NaN)
      continue
    }

    if (arg.startsWith('--block-resources=')) {
      const value = arg.slice('--block-resources='.length).trim()
      blockedResourceTypes = value
        ? value
            .split(',')
            .map((resourceType) => resourceType.trim())
            .filter(Boolean)
        : []
      continue
    }

    if (arg.startsWith('--fingerprint-profile=')) {
      fingerprintProfileId = arg.slice('--fingerprint-profile='.length)
      continue
    }

    if (arg.startsWith('--proxy=')) {
      proxyServer = arg.slice('--proxy='.length)
      if (!proxyServer.trim()) {
        throw new Error('Error: --proxy must not be empty')
      }
    }

    if (arg === '--no-sandbox') {
      noSandbox = true
    }
  }

  return createCrawlOptions({
    expectedSelector,
    blockedResourceTypes,
    fingerprintProfileId,
    noSandbox,
    pageLoadTimeoutMs,
    proxyServer,
    retries,
  })
}

function getNetworkIdleTimeoutMs(pageLoadTimeoutMs: number): number {
  return pageLoadTimeoutMs === 0
    ? DEFAULT_NETWORK_IDLE_TIMEOUT_MS
    : Math.min(pageLoadTimeoutMs, DEFAULT_NETWORK_IDLE_TIMEOUT_MS)
}

function printErrorWithUsage(message: string): void {
  console.error(publicErrorMessage(message))
  console.error(USAGE_TEXT)
  process.exitCode = 1
}

function rejectUnknownCliFlags(parsedCliArguments: ParsedCliArguments): boolean {
  if (parsedCliArguments.unknownFlags.length > 0) {
    printErrorWithUsage(`Error: Unknown option(s): ${parsedCliArguments.unknownFlags.join(', ')}`)
    return true
  }

  return false
}

function parseCliCrawlOptions(optionArgs: string[]): CrawlOptions | null {
  try {
    return parseArguments(optionArgs)
  } catch (error) {
    printErrorWithUsage((error as Error).message)
    return null
  }
}

export function getProxyBrowserLaunchArgs(options: CrawlOptions): string[] {
  if (!options.proxyServer) {
    return []
  }

  const proxyUrl = new URL(options.proxyServer)
  const args = [`--proxy-server=${options.proxyServer}`, '--proxy-bypass-list=<-loopback>']
  if (proxyUrl.protocol === 'socks5:') {
    args.push(`--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE ${proxyUrl.hostname}`)
  }
  return args
}

export function getBrowserLaunchArgs(
  options: CrawlOptions,
  browserFingerprintProfile: BrowserFingerprintProfile = options.browserFingerprintProfile,
): string[] {
  return [
    ...DEFAULT_BROWSER_LAUNCH_ARGS,
    ...(options.noSandbox ? ['--no-sandbox', '--disable-setuid-sandbox'] : []),
    `--lang=${browserFingerprintProfile.navigator.language}`,
    `--window-size=${browserFingerprintProfile.window.outerWidth},${browserFingerprintProfile.window.outerHeight}`,
    ...getProxyBrowserLaunchArgs(options),
  ]
}

async function launchBrowser(
  options: CrawlOptions,
  browserFingerprintProfile: BrowserFingerprintProfile = options.browserFingerprintProfile,
  signal?: AbortSignal,
): Promise<Browser> {
  return launchChrome(
    {
      args: getBrowserLaunchArgs(options, browserFingerprintProfile),
      browser: 'chrome',
      pipe: true,
      enableExtensions: true,
      executablePath: options.executablePath,
      headless: options.headless,
      signal,
      timeout: options.timing.launchTimeoutMs,
      protocolTimeout: options.timing.protocolTimeoutMs,
    },
    browserFingerprintProfile.screen,
    options.softwareRendering,
  )
}

export function getBrowserRuntimeName(versionString: string, executablePath: string | null): string {
  const executableName = executablePath?.split('/').pop()?.toLowerCase() ?? ''

  if (executableName.includes('chromium')) {
    return 'Chromium'
  }

  if (executableName.includes('chrome')) {
    return 'Chrome'
  }

  const versionName = versionString.split('/')[0] ?? 'Browser'
  return versionName === 'HeadlessChrome' ? 'Chrome' : versionName
}

export function getBrowserRuntimeInfoParts(versionString: string, executablePath: string | null): BrowserRuntimeInfo {
  const versionMatch = versionString.match(/^([^/]+)\/(.+)$/)
  return {
    executablePath,
    name: getBrowserRuntimeName(versionString, executablePath),
    version: versionMatch?.[2] ?? versionString,
    versionString,
  }
}

async function getBrowserRuntimeInfo(
  options: CrawlOptions,
  browserFingerprintProfile: BrowserFingerprintProfile = options.browserFingerprintProfile,
): Promise<BrowserRuntimeInfo> {
  let browser: Browser | null = null

  try {
    browser = await launchBrowser(options, browserFingerprintProfile)
    return getBrowserRuntimeInfoParts(await browser.version(), browser.process()?.spawnfile ?? null)
  } finally {
    await closeBrowserQuietly(browser, options.timing.closeTimeoutMs)
  }
}

export function validateTargetUrl(url: string | undefined): string | null {
  if (!url) {
    return null
  }

  try {
    const target = new URL(url)
    return ['http:', 'https:'].includes(target.protocol) && !target.username && !target.password
      ? target.toString()
      : null
  } catch {
    return null
  }
}

function getValidatedTargetUrl(url: string): string {
  const validatedTargetUrl = validateTargetUrl(url)

  if (!validatedTargetUrl) {
    throw new Error('Error: A valid URL is required')
  }

  return validatedTargetUrl
}

async function applyBrowserFingerprintProfile(
  page: Page,
  profile: BrowserFingerprintProfile,
  browserVersion: string,
  windowTimeoutMs = browserTimingDefaults.windowTimeoutMs,
): Promise<void> {
  await page.emulateTimezone(profile.timezoneId)

  const client = await page.createCDPSession()
  // Set actual browser bounds for every profile, without JavaScript property shims.
  const { windowId } = await client.send('Browser.getWindowForTarget')
  await client.send('Browser.setWindowBounds', {
    windowId,
    bounds: {
      left: profile.window.screenX,
      top: profile.window.screenY,
      width: profile.window.outerWidth,
      height: profile.window.outerHeight,
    },
  })
  await page.bringToFront()
  await client.send('Emulation.setLocaleOverride', {
    locale: profile.locale,
  })
  await client.send('Network.setUserAgentOverride', getBrowserUserAgentOverride(profile, browserVersion))
  await client.send('Emulation.setDeviceMetricsOverride', {
    deviceScaleFactor: profile.viewport.deviceScaleFactor,
    height: profile.viewport.height,
    mobile: profile.viewport.isMobile,
    positionX: profile.window.screenX,
    positionY: profile.window.screenY,
    screenHeight: profile.screen.height,
    screenOrientation: {
      angle: profile.viewport.isLandscape ? 0 : 90,
      type: profile.viewport.isLandscape ? 'landscapePrimary' : 'portraitPrimary',
    },
    screenWidth: profile.screen.width,
    width: profile.viewport.width,
  })

  // Wait for the initial window; a separate document-start fallback handles Chromium's navigation race.
  await page.waitForFunction('window.outerWidth > 0 && window.outerHeight > 0', { timeout: windowTimeoutMs })
  await applyBrowserRuntimeEvasions(page, profile, browserVersion, client)
}

function isIgnorablePageSettleError(error: unknown): boolean {
  if (error instanceof TimeoutError) {
    return true
  }

  if (!(error instanceof Error)) {
    return false
  }

  return /cannot find context with specified id|execution context was destroyed|session closed|target closed|timeout|timed out|waiting failed|exceeded/i.test(
    error.message,
  )
}

async function waitForOptionalPageSignal(signal: AbortSignal, waiter: () => Promise<unknown>): Promise<void> {
  try {
    await waiter()
  } catch (error) {
    if (!isIgnorablePageSettleError(error)) {
      throw error
    }
  }
  signal.throwIfAborted()
}

function isIgnorableBrowserCloseError(error: unknown): boolean {
  if (!(error instanceof Error)) {
    return false
  }

  return /browser closed|connection closed|protocol error|session closed|target closed/i.test(error.message)
}

async function closeBrowserQuietly(
  browser: Browser | null,
  timeoutMs = browserTimingDefaults.closeTimeoutMs,
): Promise<void> {
  if (!browser) {
    return
  }

  const timer = setTimeout(() => browser.process()?.kill('SIGKILL'), timeoutMs)
  try {
    await browser.close()
  } catch (error) {
    if (!isIgnorableBrowserCloseError(error)) {
      // Browser shutdown is best-effort and should not override the main crawl result.
    }
  } finally {
    clearTimeout(timer)
  }
}

async function closePageQuietly(page: Page | null, timeoutMs = browserTimingDefaults.closeTimeoutMs): Promise<void> {
  if (!page) {
    return
  }

  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    await Promise.race([
      page.close(),
      new Promise<void>((resolve) => {
        timer = setTimeout(() => {
          page.browser().process()?.kill('SIGKILL')
          resolve()
        }, timeoutMs)
      }),
    ])
  } catch {
    // A rejected close can leave a live page in a reusable browser context.
    if (!page.isClosed() && page.browser().connected) await closeBrowserQuietly(page.browser(), timeoutMs)
  } finally {
    clearTimeout(timer)
  }
}

function remainingTimeout(options: CrawlOptions, timeoutMs: number): number {
  options.signal?.throwIfAborted()
  // The standalone CLI/library historically permits zero to disable a navigation timeout.
  if (timeoutMs === 0 && options.deadlineMs === undefined) return 0
  return Math.max(1, Math.min(timeoutMs || Infinity, (options.deadlineMs ?? Infinity) - Date.now()))
}

async function waitForPageSettled(
  page: Page,
  options: CrawlOptions,
  signal: AbortSignal,
  setPhase: (phase: string) => void,
  waitForIdle: boolean,
): Promise<void> {
  setPhase('dom-ready')
  await waitForOptionalPageSignal(signal, () =>
    page.waitForFunction("document.readyState === 'complete'", {
      timeout: remainingTimeout(options, options.timing.documentTimeoutMs),
      signal,
    }),
  )

  if (!waitForIdle) return
  setPhase('network-idle')
  await waitForOptionalPageSignal(signal, () =>
    page.waitForNetworkIdle({
      idleTime: options.timing.networkIdleTimeMs,
      timeout: remainingTimeout(options, options.networkIdleTimeoutMs),
      signal,
    }),
  )
}

async function readPageContent(page: Page, options: CrawlOptions): Promise<string> {
  const timeoutMs = remainingTimeout(options, options.timing.documentTimeoutMs)
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    // page.content() evaluates in the renderer and has no per-call timeout.
    // A busy page must not consume the entire attempt's remaining budget.
    return await Promise.race([
      page.content(),
      new Promise<never>((_resolve, reject) => {
        timer = setTimeout(() => reject(new TimeoutError(`HTML read exceeded ${timeoutMs} ms`)), timeoutMs)
      }),
    ])
  } finally {
    clearTimeout(timer)
  }
}

async function configurePageForCrawl(
  page: Page,
  options: CrawlOptions,
  browserFingerprintProfile: BrowserFingerprintProfile,
  browserVersion: string,
  fail: (error: unknown) => void,
  respond: (request: HTTPRequest) => Promise<void> | undefined,
): Promise<void> {
  await page.setViewport(browserFingerprintProfile.viewport)
  await applyBrowserFingerprintProfile(
    page,
    browserFingerprintProfile,
    browserVersion,
    remainingTimeout(options, options.timing.windowTimeoutMs),
  )

  // Preserve styles and fonts by default; they can affect rendering and scripts.
  await page.setBypassServiceWorker(true)
  await page.setRequestInterception(true)
  page.on('request', (request) => {
    void (async () => {
      if (request.isInterceptResolutionHandled()) {
        return
      }

      if (options.blockedResourceTypes.has(request.resourceType())) {
        await request.abort()
        return
      }
      try {
        options.signal?.throwIfAborted()
        if (request.isNavigationRequest() && request.frame() === page.mainFrame()) {
          const local = respond(request)
          if (local) {
            await local
            return
          }
          await options.navigationGuard?.(request.url())
        } else if (/^https?:\/\//.test(request.url())) {
          if ((await options.requestGuard?.(request.url())) === false) {
            if (!request.isInterceptResolutionHandled()) await request.abort('blockedbyclient')
            return
          }
        }
        options.signal?.throwIfAborted()
      } catch (error) {
        fail(error)
        if (!request.isInterceptResolutionHandled()) await request.abort('blockedbyclient')
        return
      }
      if (!request.isInterceptResolutionHandled()) await request.continue()
    })().catch(() => {
      // A page can close while an intercepted request is being resolved.
    })
  })
}

async function resolveRuntimeProfile(
  browser: Browser,
  profile: BrowserFingerprintProfile,
  options?: CrawlOptions,
): Promise<BrowserFingerprintProfile> {
  if (!profile.native) {
    if (options?.locale === undefined && options?.timezone === undefined) return profile
    const locale = options?.locale ?? profile.locale
    return {
      ...profile,
      locale,
      timezoneId: options?.timezone ?? profile.timezoneId,
      navigator:
        options?.locale === undefined
          ? profile.navigator
          : {
              ...profile.navigator,
              language: locale,
              languages: locale.includes('-') ? [locale, locale.split('-')[0]] : [locale],
            },
    }
  }
  const page = await browser.newPage()
  try {
    return await resolveNativeProfile(page, profile, options)
  } finally {
    await closePageQuietly(page, options?.timing.closeTimeoutMs)
  }
}

async function crawlPage(
  context: BrowserContext,
  targetUrl: string,
  options: CrawlOptions,
  profile: BrowserFingerprintProfile,
  runtime: BrowserRuntimeInfo,
  onPageReady?: (page: Page, targetUrl: string) => Promise<void>,
  onPageCreated?: () => void,
  progress: CrawlProgress = { phase: 'page-creation' },
): Promise<CrawlResult> {
  await options.navigationGuard?.(targetUrl)
  options.signal?.throwIfAborted()
  const setPhase = (phase: string) => {
    progress.phase = phase
    options.diagnostics?.setPhase(phase)
  }
  setPhase('page-creation')
  const page = await context.newPage().catch((error: unknown) => {
    throw rememberCrawlFailure(error, { phase: 'page-creation' })
  })
  const failure = new AbortController()
  const signal = AbortSignal.any([failure.signal, ...(options.signal ? [options.signal] : [])])
  const blockedResourceUrls = new Set<string>()
  const blockedResourceOrigins = new Set<string>()
  let capture: Awaited<ReturnType<typeof captureDocumentResponse>> | undefined
  options.diagnostics?.setPage(page, runtime, profile.id)
  let closingPage: Promise<void> | undefined
  const closePage = () => (closingPage ??= closePageQuietly(page, options.timing.closeTimeoutMs))
  const abort = () => {
    void closePage().catch(() => {
      // Cancellation cleanup must not replace the crawl's original outcome.
    })
  }
  signal.addEventListener('abort', abort, { once: true })
  onPageCreated?.()
  try {
    signal.throwIfAborted()
    setPhase('configuration')
    await configurePageForCrawl(
      page,
      {
        ...options,
        signal,
        requestGuard: (url) =>
          blockedResourceUrls.has(url) || blockedResourceOrigins.has(new URL(url).origin)
            ? false
            : options.requestGuard?.(url),
      },
      profile,
      runtime.versionString,
      (error) => failure.abort(error),
      (request) => capture?.respond(request),
    )
    const pageLoadTimeoutMs = remainingTimeout(options, options.pageLoadTimeoutMs)
    capture = await captureDocumentResponse(
      page,
      options,
      (error) => failure.abort(error),
      async (error) => {
        blockedResourceUrls.add(error.url)
        if (
          error.retryAfterMs ||
          error.status === 429 ||
          (error instanceof CrawlContentError && error.code === 'SITE_CHALLENGE')
        )
          blockedResourceOrigins.add(new URL(error.url).origin)
        await options.onResourceError?.(error)
      },
      progress,
      setPhase,
      pageLoadTimeoutMs,
      options.onRetryAfter,
    )
    setPhase('navigation')
    const response = await navigateWithRetries(page, targetUrl, {
      pageLoadTimeoutMs,
      signal,
      retryDelayMs: options.timing.retryDelayMs,
      maxRetryDelayMs: options.timing.maxRetryDelayMs,
      pendingDenial: capture.pendingDenial,
      transfer: capture.transfer,
      get retries() {
        return capture?.detected() || failure.signal.aborted ? 0 : options.retries
      },
    }).catch((error: unknown) => {
      capture?.result()
      throw error
    })
    const direct = capture.result()
    if (direct) return { ...direct, targetUrl, browserFingerprintProfile: profile, browserRuntimeInfo: runtime }
    // Cached documents may only be visible to Puppeteer's navigation observer.
    if (progress.upstreamStatus === undefined) {
      recordMainResponse(progress, response.status(), response.statusText(), response.headers()['cf-ray'])
    }
    const responseHeaders = response.headers()
    const retryAfterMs = parseRetryAfter(responseHeaders['retry-after'])
    if (options.responseType === 'json')
      throw new CrawlContentError('CONTENT_MISMATCH', response.url(), 'Missing original JSON response', retryAfterMs)
    setPhase('initial-content')
    validatePageContent(await readPageContent(page, options), page.url(), undefined, retryAfterMs)
    // Chromium's JSON viewer has no page scripts or assets to settle. Keep its rendered HTML
    // and the usual waits for explicit page work and server-initiated refreshes.
    const jsonViewer =
      !onPageReady &&
      !options.expectedSelector &&
      !responseHeaders.refresh &&
      responseHeaders['content-type']?.split(';', 1)[0].trim().toLowerCase() === 'application/json'
    await waitForPageSettled(page, options, signal, setPhase, !jsonViewer)
    if (onPageReady) {
      setPhase('page-ready')
      await onPageReady(page, targetUrl)
    }
    setPhase('final-content')
    const before = await capture.document()
    const content = await readPageContent(page, options)
    const document = await capture.document()
    if (before.loader !== document.loader || before.url !== document.url)
      throw new Error('Main document changed during HTML capture')
    const finalDirect = capture.result()
    if (finalDirect)
      return { ...finalDirect, targetUrl, browserFingerprintProfile: profile, browserRuntimeInfo: runtime }
    const final = document.response
    const headers = Object.fromEntries(Object.entries(final.headers).map(([key, value]) => [key.toLowerCase(), value]))
    const finalRetryAfter = parseRetryAfter(headers['retry-after'])
    recordMainResponse(progress, final.status, final.statusText, headers['cf-ray'])
    setPhase('validation')
    if ((final.status < 200 || final.status >= 300) && final.status !== 304) {
      validatePageContent(content, document.url, undefined, finalRetryAfter)
      throw new CrawlHttpError({
        status: () => final.status,
        statusText: () => final.statusText,
        headers: () => headers,
        url: () => document.url,
      })
    }
    validatePageContent(content, document.url, options.expectedSelector, finalRetryAfter)
    signal.throwIfAborted()
    progress.headersMs = document.headersMs
    return {
      browserFingerprintProfile: profile,
      browserRuntimeInfo: runtime,
      content,
      targetUrl,
      finalUrl: document.url,
      status: final.status,
    }
  } catch (caught) {
    // The attempt timer can interrupt a later navigation, including during final HTML capture.
    // Keep the first abort reason so page teardown cannot mask it with a protocol error.
    const error: unknown = signal.aborted ? signal.reason : caught
    throw rememberCrawlFailure(navigationFailure(error, capture?.pendingDenial()), progress)
  } finally {
    options.diagnostics?.setPage()
    signal.removeEventListener('abort', abort)
    await closePage()
    await capture?.close()
  }
}

/** Reuse one browser and bounded per-origin sessions; the caller must serialize crawls. */
export async function createChromlerSession(requestOptions: CrawlRequestOptions = {}): Promise<{
  crawl: (
    url: string,
    options?: Pick<
      CrawlRequestOptions,
      | 'expectedSelector'
      | 'responseType'
      | 'pageLoadTimeoutMs'
      | 'signal'
      | 'deadlineMs'
      | 'navigationGuard'
      | 'requestGuard'
      | 'onResourceError'
      | 'onRetryAfter'
      | 'onPageReady'
    > & { progress?: CrawlProgress },
  ) => Promise<CrawlResult>
  close: () => Promise<void>
  connected: () => boolean
  runtime?: () => BrowserRuntimeInfo
  profile?: () => BrowserFingerprintProfile
}> {
  const options = createCrawlOptions(requestOptions)
  // Bound startup protocol calls without shortening protocol timeouts for subsequent crawls.
  const startup = new AbortController()
  const timer = options.timing.launchTimeoutMs
    ? setTimeout(() => startup.abort(new TimeoutError('Browser launch timed out')), options.timing.launchTimeoutMs)
    : undefined
  let startingBrowser: Browser | null = null
  try {
    const browser = await launchBrowser(options, options.browserFingerprintProfile, startup.signal)
    startingBrowser = browser
    const profile = await resolveRuntimeProfile(browser, options.browserFingerprintProfile, options)
    const runtime = getBrowserRuntimeInfoParts(await browser.version(), browser.process()?.spawnfile ?? null)
    startup.signal.throwIfAborted()
    const contexts = new Map<string, BrowserContext>()
    let crawling = false
    let closing: Promise<void> | undefined
    const close = () => (closing ??= closeBrowserQuietly(browser, options.timing.closeTimeoutMs))
    return {
      connected: () => !closing && browser.connected,
      runtime: () => runtime,
      profile: () => profile,
      close,
      crawl: async (url, overrides = {}) => {
        if (crawling) throw new Error('A browser session supports only one crawl at a time')
        crawling = true
        const effective = { ...options, ...overrides }
        let removeRules: (() => Promise<void>) | undefined
        const abortPreparation = () => {
          // Context/page creation can hang before there is a page available to close.
          void close().catch(() => undefined)
        }
        effective.signal?.addEventListener('abort', abortPreparation, { once: true })
        try {
          effective.signal?.throwIfAborted()
          const targetUrl = getValidatedTargetUrl(url)
          const origin = new URL(targetUrl).origin
          let context = contexts.get(origin)
          if (!context) {
            if (overrides.progress) overrides.progress.phase = 'browser-context'
            effective.diagnostics?.setPhase('browser-context')
            try {
              if (contexts.size >= (options.maxContexts ?? 8)) {
                const oldest = contexts.entries().next().value
                if (oldest) {
                  contexts.delete(oldest[0])
                  await oldest[1].close()
                }
              }
              context = await browser.createBrowserContext()
              contexts.set(origin, context)
            } catch (error) {
              throw rememberCrawlFailure(error, { phase: 'browser-context' })
            }
          }
          // Rules apply to the browser. Install only for this serialized JSON crawl.
          if (effective.responseType === 'json') removeRules = await installJsonEncodingRules(browser)
          effective.networkIdleTimeoutMs =
            requestOptions.networkIdleTimeoutMs ?? getNetworkIdleTimeoutMs(effective.pageLoadTimeoutMs)
          return await crawlPage(
            context,
            targetUrl,
            effective,
            profile,
            runtime,
            effective.onPageReady,
            () => effective.signal?.removeEventListener('abort', abortPreparation),
            overrides.progress,
          )
        } catch (error) {
          const { phase } = crawlFailureContext(error)
          // A browser can still be connected after failing to create a usable page.
          if (phase === 'browser-context' || phase === 'page-creation') await close()
          throw error
        } finally {
          effective.signal?.removeEventListener('abort', abortPreparation)
          // Never reuse a browser whose normal content decoding could not be restored.
          if (removeRules) await removeRules().catch(close)
          crawling = false
        }
      },
    }
  } catch (error) {
    const failure: unknown = startup.signal.aborted ? startup.signal.reason : error
    await closeBrowserQuietly(startingBrowser, options.timing.closeTimeoutMs)
    throw failure
  } finally {
    clearTimeout(timer)
  }
}

async function handleBrowserVersionMode(crawlOptions: CrawlOptions): Promise<void> {
  try {
    console.log(formatCliRuntimeVersion(await getBrowserRuntimeInfo(crawlOptions)))
  } catch (error) {
    console.error(`Error while retrieving browser version: ${publicErrorMessage((error as Error).message)}`)
    process.exitCode = 1
  }
}

async function handleDefaultCrawlMode(parsedCliArguments: ParsedCliArguments): Promise<void> {
  if (parsedCliArguments.extraPositionals.length > 0) {
    printErrorWithUsage('Error: Unexpected extra argument')
    return
  }
  const targetUrl = parsedCliArguments.targetUrl ?? undefined

  if (!targetUrl || !validateTargetUrl(targetUrl)) {
    printErrorWithUsage('Error: A valid URL is required')
    return
  }

  try {
    const origins = new Set([new URL(targetUrl).origin])
    const options: WorkerCrawlOptions = {}
    const statuses: number[] = []
    for (const arg of parsedCliArguments.optionArgs) {
      const separator = arg.indexOf('=')
      const value = arg.slice(separator + 1)
      switch (arg.slice(0, separator)) {
        case '--allow-origin':
          origins.add(value)
          break
        case '--extra-block-status':
          statuses.push(parsePositiveInteger(value, NaN))
          break
        case '--response-type':
          if (value !== 'json') throw new Error('Expected --response-type=json')
          options.responseType = value
          break
        case '--expect-selector':
          options.expectedSelector = value
          break
        case '--timeout':
          options.pageLoadTimeoutMs = parsePositiveInteger(value, NaN)
          if (!Number.isSafeInteger(options.pageLoadTimeoutMs)) throw new Error('Invalid navigation timeout')
          break
        default:
          throw new Error('Configure browser and retry settings on the worker')
      }
    }
    const result = await crawl(targetUrl, { ...options, allowedOrigins: [...origins], extraBlockStatuses: statuses })
    if (result.encoding === 'base64') process.stdout.write(Buffer.from(result.content, 'base64'))
    else if (options.responseType === 'json') process.stdout.write(result.content)
    else console.log(result.content)
  } catch (error) {
    console.error('Crawl failed:', publicErrorMessage((error as Error).message))
    process.exitCode = 1
  }
}

async function main(): Promise<void> {
  const parsedCliArguments = parseCliArguments(rawCliArguments)

  if (parsedCliArguments.helpRequested) {
    printUsage()
    return
  }

  if (rejectUnknownCliFlags(parsedCliArguments)) {
    return
  }

  if (parsedCliArguments.browserVersionRequested) {
    const crawlOptions = parseCliCrawlOptions(parsedCliArguments.optionArgs)
    if (crawlOptions) await handleBrowserVersionMode(crawlOptions)
    return
  }

  if (parsedCliArguments.cliVersionRequested) {
    console.log(getCliVersion())
    return
  }

  await handleDefaultCrawlMode(parsedCliArguments)
}

export function isExecutedDirectly(entryFilePath: string | undefined = process.argv[1]): boolean {
  if (!entryFilePath) {
    return false
  }

  try {
    return realpathSync(entryFilePath) === realpathSync(fileURLToPath(import.meta.url))
  } catch {
    return false
  }
}

if (isExecutedDirectly()) {
  void main().catch((error) => {
    console.error(`Unexpected error: ${publicErrorMessage((error as Error).message)}`)
    process.exitCode = 1
  })
}
