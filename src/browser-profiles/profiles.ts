import {
  DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS,
  BROWSER_WINDOW_CHROME_HEIGHT,
  type BrowserFingerprintProfileCategory,
  type BrowserFingerprintProfilePreset,
  type BrowserUserAgentPreset,
  type BrowserWebGlPreset,
} from './presets.ts'

export type { BrowserFingerprintProfileCategory } from './presets.ts'

export type BrowserViewportProfile = {
  deviceScaleFactor: number
  hasTouch: boolean
  height: number
  isLandscape: boolean
  isMobile: boolean
  width: number
}

export type BrowserScreenProfile = {
  availHeight: number
  availLeft: number
  availTop: number
  availWidth: number
  colorDepth: number
  height: number
  pixelDepth: number
  width: number
}

export type BrowserWindowProfile = {
  outerHeight: number
  outerWidth: number
  screenX: number
  screenY: number
}

export type BrowserNavigatorProfile = {
  language: string
  languages: string[]
  platform: string
  vendor: string
}

export type BrowserUserAgentProfile = BrowserUserAgentPreset
export type BrowserWebGlProfile = BrowserWebGlPreset

export type BrowserUserAgentMetadata = {
  architecture: string
  bitness?: string
  fullVersion: string
  mobile: boolean
  model: string
  platform: string
  platformVersion: string
  wow64?: boolean
}

export type BrowserUserAgentOverride = {
  acceptLanguage: string
  platform: string
  userAgent: string
  userAgentMetadata: BrowserUserAgentMetadata
}

export type BrowserFingerprintProfile = {
  native?: boolean
  category: BrowserFingerprintProfileCategory
  id: string
  label: string
  locale: string
  navigator: BrowserNavigatorProfile
  screen: BrowserScreenProfile
  timezoneId: string
  userAgent: BrowserUserAgentProfile
  viewport: BrowserViewportProfile
  webgl: BrowserWebGlProfile
  window: BrowserWindowProfile
}

const DEFAULT_NAVIGATOR_VENDOR = 'Google Inc.'
const DEFAULT_SCREEN_EXTRA_HEIGHT = 120

function getNavigatorLanguages(locale: string): string[] {
  const baseLanguage = locale.split('-')[0] ?? locale
  return baseLanguage === locale ? [locale] : [locale, baseLanguage]
}

export function normalizeBrowserVersion(versionString: string): string {
  return versionString.replace(/^[^/]+\//, '')
}

export function getBrowserMajorVersion(versionString: string): string {
  return normalizeBrowserVersion(versionString).split('.')[0] ?? versionString
}

export function createBrowserFingerprintProfile(preset: BrowserFingerprintProfilePreset): BrowserFingerprintProfile {
  const navigatorLanguages = getNavigatorLanguages(preset.locale)
  const viewport: BrowserViewportProfile = {
    width: preset.viewport.width,
    height: preset.viewport.height,
    deviceScaleFactor: preset.viewport.deviceScaleFactor,
    isMobile: false,
    hasTouch: false,
    isLandscape: preset.viewport.width >= preset.viewport.height,
  }

  return {
    category: preset.category,
    id: preset.id,
    label: preset.label,
    locale: preset.locale,
    navigator: {
      language: navigatorLanguages[0],
      languages: navigatorLanguages,
      platform: preset.navigatorPlatform,
      vendor: DEFAULT_NAVIGATOR_VENDOR,
    },
    screen: {
      width: preset.screen?.width ?? viewport.width,
      height: preset.screen?.height ?? viewport.height + DEFAULT_SCREEN_EXTRA_HEIGHT,
      availWidth: preset.screen?.width ?? viewport.width,
      availHeight: preset.screen?.height ?? viewport.height + DEFAULT_SCREEN_EXTRA_HEIGHT,
      availLeft: 0,
      availTop: 0,
      colorDepth: 24,
      pixelDepth: 24,
    },
    timezoneId: preset.timezoneId,
    userAgent: preset.userAgent,
    viewport,
    webgl: {
      ...preset.webgl,
    },
    window: {
      outerWidth: viewport.width,
      outerHeight: viewport.height + BROWSER_WINDOW_CHROME_HEIGHT,
      screenX: 0,
      screenY: 0,
    },
  }
}

export function getBrowserUserAgentOverride(
  profile: BrowserFingerprintProfile,
  browserVersion: string,
): BrowserUserAgentOverride {
  const normalizedBrowserVersion = normalizeBrowserVersion(browserVersion)

  return {
    // CDP expects language tags; Chromium adds HTTP quality weights itself.
    // Supplying weights here leaks strings such as "de;q=0.9" into navigator.languages.
    acceptLanguage: profile.navigator.languages.join(','),
    platform: profile.navigator.platform,
    userAgent:
      `Mozilla/5.0 (${profile.userAgent.platformToken}) AppleWebKit/537.36 ` +
      `(KHTML, like Gecko) Chrome/${getBrowserMajorVersion(browserVersion)}.0.0.0 Safari/537.36`,
    userAgentMetadata: {
      architecture: profile.userAgent.architecture,
      bitness: profile.userAgent.bitness,
      fullVersion: normalizedBrowserVersion,
      mobile: profile.userAgent.mobile,
      model: profile.userAgent.model,
      platform: profile.userAgent.platform,
      platformVersion: profile.userAgent.platformVersion,
      wow64: profile.userAgent.wow64,
    },
  }
}

export const DEFAULT_BROWSER_FINGERPRINT_PROFILES = DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.map(
  createBrowserFingerprintProfile,
)

export const DEFAULT_BROWSER_FINGERPRINT_PROFILE_ID = 'windows11-nl-1920'

const defaultPreset = (() => {
  const preset = DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.find(
    (candidate) => candidate.id === DEFAULT_BROWSER_FINGERPRINT_PROFILE_ID,
  )
  if (!preset) throw new Error('The default browser fingerprint preset is missing')
  return preset
})()

export const DEFAULT_BROWSER_FINGERPRINT_PROFILE = createBrowserFingerprintProfile(defaultPreset)

export const DEFAULT_VIEWPORT = DEFAULT_BROWSER_FINGERPRINT_PROFILE.viewport

export function getDefaultBrowserFingerprintProfile(
  viewport: Pick<BrowserViewportProfile, 'height' | 'width'> = DEFAULT_VIEWPORT,
): BrowserFingerprintProfile {
  return createBrowserFingerprintProfile({
    ...defaultPreset,
    viewport: {
      ...defaultPreset.viewport,
      ...viewport,
    },
    screen: { width: viewport.width, height: viewport.height + BROWSER_WINDOW_CHROME_HEIGHT },
  })
}

export function getBrowserFingerprintProfileById(id: string): BrowserFingerprintProfile | undefined {
  if (id === 'native') {
    const template = createBrowserFingerprintProfile({
      ...defaultPreset,
      id: 'native',
      label: 'Native browser platform and GPU',
      viewport: { width: 1440, height: 820, deviceScaleFactor: 1 },
      screen: { width: 1440, height: 900 },
    })
    return { ...template, native: true }
  }
  return DEFAULT_BROWSER_FINGERPRINT_PROFILES.find((profile) => profile.id === id)
}

export function pickRandomBrowserFingerprintProfile(
  randomNumberGenerator: () => number = Math.random,
): BrowserFingerprintProfile {
  const randomNumber = randomNumberGenerator()
  const normalizedIndex = Math.min(
    DEFAULT_BROWSER_FINGERPRINT_PROFILES.length - 1,
    Math.max(0, Math.floor(randomNumber * DEFAULT_BROWSER_FINGERPRINT_PROFILES.length)),
  )

  return DEFAULT_BROWSER_FINGERPRINT_PROFILES[normalizedIndex] ?? DEFAULT_BROWSER_FINGERPRINT_PROFILE
}
