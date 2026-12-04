import { readFileSync } from 'node:fs'

export type BrowserProfileOsFamily = 'windows' | 'macos' | 'linux'
export type BrowserProfileRegion = 'asia-pacific' | 'europe' | 'north-america'
export type BrowserProfileLanguageFamily =
  | 'english'
  | 'germanic'
  | 'japanese'
  | 'romance'
  | 'slavic'
  | 'baltic'
  | 'uralic'

export type BrowserFingerprintProfileCategory = {
  languageFamily: BrowserProfileLanguageFamily
  osFamily: BrowserProfileOsFamily
  region: BrowserProfileRegion
}

export type BrowserUserAgentPreset = {
  architecture: string
  bitness?: string
  mobile: boolean
  model: string
  platform: string
  platformToken: string
  platformVersion: string
  wow64?: boolean
}

export type BrowserWebGlPreset = {
  renderer: string
  vendor: string
}

export type BrowserFingerprintProfilePreset = {
  category: BrowserFingerprintProfileCategory
  id: string
  label: string
  locale: string
  navigatorPlatform: string
  timezoneId: string
  userAgent: BrowserUserAgentPreset
  viewport: {
    deviceScaleFactor: number
    height: number
    width: number
  }
  screen?: { width: number; height: number }
  webgl: BrowserWebGlPreset
}

export const BROWSER_WINDOW_CHROME_HEIGHT = 80

const SUPPORTED_OS_FAMILIES = new Set<BrowserProfileOsFamily>(['windows', 'macos'])
const SUPPORTED_REGIONS = new Set<BrowserProfileRegion>(['asia-pacific', 'europe', 'north-america'])
const SUPPORTED_LANGUAGE_FAMILIES = new Set<BrowserProfileLanguageFamily>([
  'english',
  'germanic',
  'japanese',
  'romance',
  'slavic',
  'baltic',
  'uralic',
])
const LANGUAGE_FAMILY_BY_LOCALE_PREFIX: Record<string, BrowserProfileLanguageFamily> = {
  bg: 'slavic',
  cs: 'slavic',
  de: 'germanic',
  en: 'english',
  es: 'romance',
  et: 'uralic',
  fr: 'romance',
  it: 'romance',
  ja: 'japanese',
  lv: 'baltic',
  nb: 'germanic',
  nl: 'germanic',
  ro: 'romance',
  sr: 'slavic',
  sv: 'germanic',
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function getString(record: Record<string, unknown>, key: string, context: string, allowEmpty = false): string {
  const value = record[key]

  if (typeof value !== 'string') {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must be a string`)
  }

  if (!allowEmpty && value.trim() === '') {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must not be empty`)
  }

  return value
}

function getOptionalString(record: Record<string, unknown>, key: string, context: string): string | undefined {
  const value = record[key]

  if (value === undefined) {
    return undefined
  }

  return getString(record, key, context)
}

function getBoolean(record: Record<string, unknown>, key: string, context: string): boolean {
  const value = record[key]

  if (typeof value !== 'boolean') {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must be a boolean`)
  }

  return value
}

function getPositiveInteger(record: Record<string, unknown>, key: string, context: string): number {
  const value = record[key]

  if (typeof value !== 'number' || !Number.isInteger(value) || value <= 0) {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must be a positive integer`)
  }

  return value
}

function getPositiveNumber(record: Record<string, unknown>, key: string, context: string): number {
  const value = record[key]

  if (typeof value !== 'number' || !Number.isFinite(value) || value <= 0) {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must be a positive number`)
  }

  return value
}

function getRecord(record: Record<string, unknown>, key: string, context: string): Record<string, unknown> {
  const value = record[key]

  if (!isRecord(value)) {
    throw new Error(`Invalid browser profile preset ${context}: "${key}" must be an object`)
  }

  return value
}

function getEnumValue<T extends string>(
  record: Record<string, unknown>,
  key: string,
  allowedValues: ReadonlySet<T>,
  context: string,
): T {
  const value = getString(record, key, context)

  if (!allowedValues.has(value as T)) {
    throw new Error(
      `Invalid browser profile preset ${context}: "${key}" must be one of ${Array.from(allowedValues).join(', ')}`,
    )
  }

  return value as T
}

function validateLocaleAndTimezone(locale: string, timezoneId: string, context: string): void {
  try {
    Intl.getCanonicalLocales(locale)
  } catch {
    throw new Error(`Invalid browser profile preset ${context}: "locale" is not a valid BCP 47 locale`)
  }

  try {
    new Intl.DateTimeFormat(locale, { timeZone: timezoneId }).format(0)
  } catch {
    throw new Error(`Invalid browser profile preset ${context}: "timezoneId" is not a valid IANA timezone`)
  }
}

function parseBrowserFingerprintProfileCategory(
  rawCategory: Record<string, unknown>,
  context: string,
): BrowserFingerprintProfileCategory {
  return {
    languageFamily: getEnumValue(rawCategory, 'languageFamily', SUPPORTED_LANGUAGE_FAMILIES, context),
    osFamily: getEnumValue(rawCategory, 'osFamily', SUPPORTED_OS_FAMILIES, context),
    region: getEnumValue(rawCategory, 'region', SUPPORTED_REGIONS, context),
  }
}

function parseBrowserUserAgentPreset(rawUserAgent: Record<string, unknown>, context: string): BrowserUserAgentPreset {
  return {
    architecture: getString(rawUserAgent, 'architecture', context),
    bitness: getOptionalString(rawUserAgent, 'bitness', context),
    mobile: getBoolean(rawUserAgent, 'mobile', context),
    model: getString(rawUserAgent, 'model', context, true),
    platform: getString(rawUserAgent, 'platform', context),
    platformToken: getString(rawUserAgent, 'platformToken', context),
    platformVersion: getString(rawUserAgent, 'platformVersion', context),
    wow64: rawUserAgent.wow64 === undefined ? undefined : getBoolean(rawUserAgent, 'wow64', context),
  }
}

function parseBrowserWebGlPreset(rawWebGl: Record<string, unknown>, context: string): BrowserWebGlPreset {
  return {
    renderer: getString(rawWebGl, 'renderer', context),
    vendor: getString(rawWebGl, 'vendor', context),
  }
}

function parseBrowserViewportPreset(
  rawViewport: Record<string, unknown>,
  context: string,
): BrowserFingerprintProfilePreset['viewport'] {
  return {
    deviceScaleFactor: getPositiveNumber(rawViewport, 'deviceScaleFactor', context),
    height: getPositiveInteger(rawViewport, 'height', context),
    width: getPositiveInteger(rawViewport, 'width', context),
  }
}

function validatePresetCategoryConsistency(preset: BrowserFingerprintProfilePreset, context: string): void {
  const localePrefix = preset.locale.split('-')[0] ?? preset.locale
  const expectedLanguageFamily = LANGUAGE_FAMILY_BY_LOCALE_PREFIX[localePrefix]

  if (expectedLanguageFamily && preset.category.languageFamily !== expectedLanguageFamily) {
    throw new Error(
      `Invalid browser profile preset ${context}: category.languageFamily must be "${expectedLanguageFamily}" for locale "${preset.locale}"`,
    )
  }

  if (preset.category.osFamily === 'windows') {
    if (preset.navigatorPlatform !== 'Win32') {
      throw new Error(`Invalid browser profile preset ${context}: Windows presets must use navigatorPlatform "Win32"`)
    }

    if (preset.userAgent.platform !== 'Windows') {
      throw new Error(
        `Invalid browser profile preset ${context}: Windows presets must use userAgent.platform "Windows"`,
      )
    }
  }

  if (preset.category.osFamily === 'macos') {
    if (preset.navigatorPlatform !== 'MacIntel') {
      throw new Error(`Invalid browser profile preset ${context}: macOS presets must use navigatorPlatform "MacIntel"`)
    }

    if (preset.userAgent.platform !== 'macOS') {
      throw new Error(`Invalid browser profile preset ${context}: macOS presets must use userAgent.platform "macOS"`)
    }
  }
}

function validatePresetDesktopConsistency(preset: BrowserFingerprintProfilePreset, context: string): void {
  const ua = preset.userAgent
  const platformToken =
    preset.category.osFamily === 'windows' ? 'Windows NT 10.0; Win64; x64' : 'Macintosh; Intel Mac OS X 10_15_7'
  if (
    ua.platformToken !== platformToken ||
    ua.mobile ||
    ua.model !== '' ||
    ua.wow64 === true ||
    ua.bitness !== '64' ||
    !['x86', 'arm'].includes(ua.architecture) ||
    !/^\d+\.\d+\.\d+$/.test(ua.platformVersion)
  ) {
    throw new Error(`Invalid browser profile preset ${context}: desktop User-Agent and Client Hints disagree`)
  }
  if (preset.category.osFamily === 'macos' && ua.architecture !== 'arm') {
    throw new Error(`Invalid browser profile preset ${context}: Apple Silicon profiles require arm architecture`)
  }
  if (
    preset.screen &&
    (preset.viewport.width > preset.screen.width ||
      preset.viewport.height + BROWSER_WINDOW_CHROME_HEIGHT > preset.screen.height)
  ) {
    throw new Error(`Invalid browser profile preset ${context}: screen must contain the viewport and browser window`)
  }
  const vendor = ['Intel', 'AMD', 'NVIDIA', 'Apple'].find((name) => preset.webgl.vendor.includes(name))
  if (!vendor || !preset.webgl.renderer.includes(vendor)) {
    throw new Error(`Invalid browser profile preset ${context}: WebGL vendor and renderer disagree`)
  }
}

function validatePresetWebGlConsistency(preset: BrowserFingerprintProfilePreset, context: string): void {
  if (preset.category.osFamily === 'windows' && !/Direct3D/i.test(preset.webgl.renderer)) {
    throw new Error(
      `Invalid browser profile preset ${context}: Windows presets must use a Direct3D-based WebGL renderer`,
    )
  }

  if (preset.category.osFamily === 'macos') {
    if (!/Apple/i.test(preset.webgl.vendor)) {
      throw new Error(
        `Invalid browser profile preset ${context}: macOS presets must use an Apple-flavored WebGL vendor`,
      )
    }

    if (!/Metal Renderer/i.test(preset.webgl.renderer)) {
      throw new Error(`Invalid browser profile preset ${context}: macOS presets must use a Metal-based WebGL renderer`)
    }
  }
}

function parseBrowserFingerprintProfilePreset(
  rawPreset: unknown,
  presetIndex: number,
): BrowserFingerprintProfilePreset {
  const context = `at index ${presetIndex}`

  if (!isRecord(rawPreset)) {
    throw new Error(`Invalid browser profile preset ${context}: each preset must be an object`)
  }

  const preset: BrowserFingerprintProfilePreset = {
    category: parseBrowserFingerprintProfileCategory(getRecord(rawPreset, 'category', context), context),
    id: getString(rawPreset, 'id', context),
    label: getString(rawPreset, 'label', context),
    locale: getString(rawPreset, 'locale', context),
    navigatorPlatform: getString(rawPreset, 'navigatorPlatform', context),
    timezoneId: getString(rawPreset, 'timezoneId', context),
    userAgent: parseBrowserUserAgentPreset(getRecord(rawPreset, 'userAgent', context), context),
    viewport: parseBrowserViewportPreset(getRecord(rawPreset, 'viewport', context), context),
    ...(rawPreset.screen === undefined
      ? {}
      : {
          screen: {
            width: getPositiveInteger(getRecord(rawPreset, 'screen', context), 'width', context),
            height: getPositiveInteger(getRecord(rawPreset, 'screen', context), 'height', context),
          },
        }),
    webgl: parseBrowserWebGlPreset(getRecord(rawPreset, 'webgl', context), context),
  }

  validateLocaleAndTimezone(preset.locale, preset.timezoneId, context)
  validatePresetCategoryConsistency(preset, context)
  validatePresetWebGlConsistency(preset, context)
  validatePresetDesktopConsistency(preset, context)
  if (!/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(preset.id) || ['native', 'random'].includes(preset.id)) {
    throw new Error(`Invalid browser profile preset ${context}: invalid or reserved preset id`)
  }
  return preset
}

export function parseBrowserFingerprintProfilePresets(rawPresets: unknown): BrowserFingerprintProfilePreset[] {
  if (!Array.isArray(rawPresets)) {
    throw new Error('Invalid browser profile presets: root JSON value must be an array')
  }

  if (rawPresets.length === 0) {
    throw new Error('Invalid browser profile presets: at least one preset is required')
  }

  const presets = rawPresets.map((rawPreset, index) => parseBrowserFingerprintProfilePreset(rawPreset, index))
  const seenPresetIds = new Set<string>()

  for (const preset of presets) {
    if (seenPresetIds.has(preset.id)) {
      throw new Error(`Invalid browser profile presets: duplicate preset id "${preset.id}"`)
    }

    seenPresetIds.add(preset.id)
  }

  return presets
}

function loadBrowserFingerprintProfilePresets(): BrowserFingerprintProfilePreset[] {
  const presetsFileUrl = new URL('./presets.json', import.meta.url)
  const rawPresetsText = readFileSync(presetsFileUrl, 'utf8')

  try {
    return parseBrowserFingerprintProfilePresets(JSON.parse(rawPresetsText) as unknown)
  } catch (error) {
    throw new Error(
      `Failed to load browser profile presets from ${presetsFileUrl.pathname}: ${(error as Error).message}`,
      { cause: error },
    )
  }
}

/**
 * These are curated OS/locale/timezone/screen/WebGL combinations, not Chrome-version snapshots.
 * The actual browser version is filled in at runtime from `browser.version()`.
 */
export const DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS = loadBrowserFingerprintProfilePresets()
