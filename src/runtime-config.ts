import { providerFilters, type VpnProvider } from './vpn-providers.ts'
import { readFile } from 'node:fs/promises'
import { isIP } from 'node:net'
import { relative, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { getNodeValue, parseTree, printParseErrorCode, type Node as JsonNode, type ParseError } from 'jsonc-parser'
import { configurationSchema, type Schema } from './config-schema.ts'
import { getBrowserProfileCountry } from './browser-profiles/countries.ts'
import type {
  requestDefaults,
  browserTimingDefaults,
  verificationDefaults,
  vpnMetadataDefaults,
  httpTimingDefaults,
  diagnosticDefaults,
  httpStatusDefaults,
  setupDefaults,
  RecoverySettings,
  UpdateSettings,
} from './operational-settings.ts'
import type { AutomaticBrowserOs } from './browser-profiles/automatic.ts'

export function isManagedBrowserPath(path: string, root = '/app/browsers'): boolean {
  const [directory] = relative(root, path).split(sep)
  return directory === 'installations' || directory === 'staging'
}

export type VpnConfig = {
  provider: VpnProvider
  countries: string[]
  regions: string[]
  cities: string[]
  names: string[]
  hostnames: string[]
  recovery: { automatic: true }
  serverUpdates: { intervalHours: number; minRatio: number }
}
export type RuntimeConfig = {
  version: 1
  setup: typeof setupDefaults
  httpStatus: typeof httpStatusDefaults
  vpns: { browser: VpnConfig; http: VpnConfig & { enabled: boolean } }
  chromler: typeof requestDefaults & {
    browser: typeof browserTimingDefaults & {
      headless: boolean
      softwareRendering: boolean
      os: AutomaticBrowserOs
      executablePath: string
      blockedResourceTypes: string[]
      networkIdleTimeoutMs: number
      maxContexts: number
    }
    http: typeof httpTimingDefaults
    vpnRotation: RecoverySettings
    vpnMetadata: typeof vpnMetadataDefaults
    browserUpdates: UpdateSettings
    minIntervalMs: number
    maxQueue: number
    queueTimeoutMs: number
    maxJobsPerBrowser: number
    statePath: string
    exitVerification: typeof verificationDefaults & { expectedIps: string[]; forbiddenIps: string[]; cacheMs: number }
  }
  debug: typeof diagnosticDefaults & { enabled: boolean; pollIntervalMs: number }
}

export class ConfigurationError extends Error {}

export function isPublicHttpsOrigin(value: unknown): value is string {
  if (typeof value !== 'string' || value.length > 256) return false
  try {
    const url = new URL(value)
    return (
      url.origin === value &&
      url.protocol === 'https:' &&
      !isIP(url.hostname.replace(/[[\]]/g, '')) &&
      url.hostname.includes('.') &&
      !url.hostname.includes('*') &&
      !url.hostname.endsWith('.localhost') &&
      !url.port &&
      !url.username &&
      !url.password
    )
  } catch {
    return false
  }
}

export function parseRuntimeConfig(text: string, filename = 'config.jsonc'): RuntimeConfig {
  const errors: ParseError[] = []
  const root = parseTree(text, errors, { allowTrailingComma: true, disallowComments: false })
  const fail = (message: string, node?: JsonNode, offset = node?.offset ?? 0): never => {
    const preceding = text.slice(0, offset).split('\n')
    throw new ConfigurationError(
      filename + ':' + preceding.length + ':' + (preceding.at(-1)!.length + 1) + ': ' + message,
    )
  }
  if (errors.length) fail(printParseErrorCode(errors[0].error), undefined, errors[0].offset)
  if (!root) fail('Expected a configuration object')
  const locations = new Map<string, JsonNode>()
  const validate = (schema: Schema, node: JsonNode | undefined, path: string): unknown => {
    if (node) locations.set(path, node)
    if (!node && schema.default !== undefined) return structuredClone(schema.default)
    if (!node && schema.type !== 'object') return undefined
    if (schema.type === 'object') {
      if (node && node.type !== 'object') fail(path + ' must be an object', node)
      const children = new Map<string, JsonNode>()
      for (const property of node?.children ?? []) {
        const key = String(property.children![0].value)
        if (children.has(key)) fail(path + '.' + key + ' is duplicated', property)
        if (!Object.hasOwn(schema.properties!, key)) fail(path + '.' + key + ' is unknown', property)
        children.set(key, property.children![1])
      }
      for (const key of schema.required ?? []) {
        if (!children.has(key)) fail(path + '.' + key + ' is required', node)
      }
      return Object.fromEntries(
        Object.entries(schema.properties!).flatMap(([key, child]) => {
          const value = validate(child, children.get(key), path ? path + '.' + key : key)
          return value === undefined ? [] : [[key, value]]
        }),
      )
    }
    const value: unknown = getNodeValue(node!)
    if (schema.type === 'array') {
      if (!Array.isArray(value)) fail(path + ' must be an array', node)
      const entries = value as unknown[]
      if (entries.length < (schema.minItems ?? 0) || entries.length > (schema.maxItems ?? Infinity))
        fail(path + ' has an invalid item count', node)
      if (schema.uniqueItems && new Set(entries.map((item) => JSON.stringify(item))).size !== entries.length)
        fail(path + ' must contain unique items', node)
      return node!.children?.map((child, i) => validate(schema.items!, child, path + '.' + i)) ?? []
    }
    if (schema.type === 'integer') {
      if (
        typeof value !== 'number' ||
        !Number.isSafeInteger(value) ||
        value < (schema.minimum ?? -Infinity) ||
        value > (schema.maximum ?? Infinity)
      )
        fail(path + ' must be an integer in ' + (schema.minimum ?? '-∞') + '…' + (schema.maximum ?? '∞'), node)
    } else if (typeof value !== schema.type) fail(path + ' must be ' + schema.type, node)
    if (schema.enum && !schema.enum.includes(value as string | number | boolean))
      fail(path + ' has an unsupported value (see config.schema.json)', node)
    if (typeof value === 'string') {
      if (
        value.length < (schema.minLength ?? 0) ||
        value.length > (schema.maxLength ?? Infinity) ||
        (schema.pattern && !new RegExp(schema.pattern).test(value))
      )
        fail(path + ' has an invalid string format or length', node)
      try {
        if (schema.format === 'origin' && !isPublicHttpsOrigin(value)) throw new Error()
        if (schema.format === 'ipv4' && isIP(value) !== 4) throw new Error()
        if (schema.format === 'locale' && !Intl.getCanonicalLocales(value).length) throw new Error()
        if (schema.format === 'timezone') new Intl.DateTimeFormat('en', { timeZone: value }).format(0)
      } catch {
        fail(path + ' must be a valid ' + schema.format, node)
      }
    }
    return value
  }
  const config = validate(configurationSchema, root, '') as RuntimeConfig
  const semantic = (path: string, message: string) => fail(path + ': ' + message, locations.get(path))
  config.vpns.browser.countries = config.vpns.browser.countries.map((name) => {
    const country = getBrowserProfileCountry(name)
    if (!country) semantic('vpns.browser.countries', 'no browser profile mapping for ' + name)
    return country!.name
  })
  for (const role of ['browser', 'http'] as const) {
    const vpn = config.vpns[role]
    try {
      providerFilters(vpn)
    } catch (error) {
      semantic('vpns.' + role, error instanceof Error ? error.message : 'unsupported provider filters')
    }
    for (const field of ['countries', 'regions', 'cities', 'names', 'hostnames'] as const)
      if (new Set(vpn[field].map((item) => item.toLowerCase())).size !== vpn[field].length)
        semantic('vpns.' + role + '.' + field, 'case-insensitive duplicates are invalid')
  }
  if (
    config.chromler.exitVerification.expectedIps.some((ip) =>
      config.chromler.exitVerification.forbiddenIps.includes(ip),
    )
  )
    semantic('chromler.exitVerification.expectedIps', 'expected and forbidden IPs must not overlap')
  const { chromler } = config
  if (
    chromler.vpnMetadata.revalidateMs > chromler.vpnMetadata.maxAgeMs ||
    chromler.vpnMetadata.healthIntervalMs > chromler.vpnMetadata.maxAgeMs ||
    chromler.vpnMetadata.retryInitialMs > chromler.vpnMetadata.retryMaxMs
  )
    semantic(
      'chromler.vpnMetadata',
      'health/revalidation intervals must fit maxAgeMs and retryInitialMs must not exceed retryMaxMs',
    )
  if (config.setup.lockPollIntervalMs > config.setup.lockTimeoutMs)
    semantic('setup', 'lockPollIntervalMs must not exceed lockTimeoutMs')
  if (config.httpStatus.headersTimeoutMs > config.httpStatus.requestTimeoutMs)
    semantic('httpStatus', 'listener headersTimeoutMs must not exceed requestTimeoutMs')
  if (chromler.navigationTimeoutMs > chromler.maxRequestTimeoutMs)
    semantic('chromler.navigationTimeoutMs', 'must not exceed maxRequestTimeoutMs')
  if (chromler.navigationTimeoutMs < 1000 || chromler.maxRequestTimeoutMs < 1000)
    semantic('chromler.navigationTimeoutMs', 'navigation and request maximum must be at least 1000 milliseconds')
  if (chromler.maxRequestTimeoutMs + chromler.processingAllowanceMs > chromler.crawlDeadlineMs)
    semantic('chromler.crawlDeadlineMs', 'must cover maxRequestTimeoutMs plus processingAllowanceMs')
  if (chromler.http.headersTimeoutMs > chromler.http.requestTimeoutMs)
    semantic('chromler.http.headersTimeoutMs', 'must not exceed requestTimeoutMs')
  if (
    chromler.vpnRotation.pollIntervalMs > chromler.vpnRotation.reconnectTimeoutMs ||
    chromler.vpnRotation.reconnectTimeoutMs > chromler.vpnRotation.cycleTimeoutMs
  )
    semantic('chromler.vpnRotation', 'pollIntervalMs <= reconnectTimeoutMs <= cycleTimeoutMs is required')
  if (
    chromler.vpnRotation.tunnelSettleMs +
      chromler.vpnRotation.reconnectTimeoutMs +
      2 * chromler.vpnRotation.controlTimeoutMs >
    chromler.vpnRotation.cycleTimeoutMs
  )
    semantic(
      'chromler.vpnRotation.cycleTimeoutMs',
      'must cover tunnelSettleMs, reconnectTimeoutMs and two control requests',
    )
  if (isManagedBrowserPath(chromler.browser.executablePath))
    semantic(
      'chromler.browser.executablePath',
      'must be outside the managed browser installation and staging directories',
    )
  if (!chromler.browserUpdates.enabled) chromler.browserUpdates.automatic = false
  if (
    chromler.browserUpdates.drainTimeoutMs +
      chromler.browserUpdates.compatibilityTimeoutMs +
      chromler.browserUpdates.rollbackTimeoutMs >
    chromler.browserUpdates.interruptionMs
  )
    semantic('chromler.browserUpdates.interruptionMs', 'must cover drain, compatibility and rollback budgets')
  const [windowHour, windowMinute] = chromler.browserUpdates.time.split(':').map(Number)
  if (chromler.browserUpdates.windowMs > 86400000 - (windowHour * 60 + windowMinute) * 60000)
    semantic('chromler.browserUpdates.windowMs', 'must end on the configured weekday before midnight')
  if (chromler.browser.retryDelayMs > chromler.browser.maxRetryDelayMs)
    semantic('chromler.browser.retryDelayMs', 'must not exceed maxRetryDelayMs')
  return config
}

export async function loadRuntimeConfig(path = '/app/config.jsonc'): Promise<RuntimeConfig> {
  let source: string
  try {
    source = await readFile(path, 'utf8')
  } catch {
    throw new ConfigurationError('Required JSONC configuration cannot be read: ' + path)
  }
  if (Buffer.byteLength(source) > 256 * 1024) throw new ConfigurationError('Configuration exceeds 256 KiB')
  return parseRuntimeConfig(source, path)
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {
    await loadRuntimeConfig(process.argv[2])
    console.log('JSONC configuration is valid.')
  } catch (error) {
    console.error(error instanceof ConfigurationError ? error.message : 'Configuration validation failed')
    process.exitCode = 1
  }
}
