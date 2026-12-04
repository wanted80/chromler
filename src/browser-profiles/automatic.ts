import { BROWSER_PROFILE_COUNTRIES, getBrowserProfileCountry } from './countries.ts'
import { DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS, parseBrowserFingerprintProfilePresets } from './presets.ts'
import {
  createBrowserFingerprintProfile,
  getBrowserFingerprintProfileById,
  type BrowserFingerprintProfile,
} from './profiles.ts'

export type AutomaticBrowserOs = 'windows' | 'macos' | 'native'

const templates = { windows: 'windows11-nl-1920', macos: 'macos-nl-1440' } as const

// Keep explicit CLI/library presets (and their random pool) independent of worker selection.
export const AUTOMATIC_BROWSER_PROFILES = parseBrowserFingerprintProfilePresets(
  Object.entries(templates).flatMap(([os, id]) => {
    const template = DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.find((preset) => preset.id === id)
    if (!template) throw new Error('Missing automatic browser hardware template: ' + id)
    return BROWSER_PROFILE_COUNTRIES.map((country) => ({
      id: os + '-' + country.code,
      label: (os === 'windows' ? 'Windows 11' : 'macOS') + ' • ' + country.name,
      locale: country.locale,
      navigatorPlatform: template.navigatorPlatform,
      timezoneId: country.timezoneId,
      category: {
        osFamily: template.category.osFamily,
        region: 'europe',
        languageFamily: country.languageFamily,
      },
      userAgent: template.userAgent,
      viewport: template.viewport,
      screen: template.screen,
      webgl: template.webgl,
    }))
  }),
).map(createBrowserFingerprintProfile)

export function getAutomaticBrowserProfile(
  countryCode: string,
  os: AutomaticBrowserOs = 'windows',
): BrowserFingerprintProfile {
  if (os === 'native') {
    const country = getBrowserProfileCountry(countryCode)
    if (!country) throw new Error('Unsupported automatic browser country')
    const profile = getBrowserFingerprintProfileById('native')!
    profile.id = 'native-' + country.code
    profile.label = 'Native Chrome • ' + country.name
    profile.locale = country.locale
    profile.timezoneId = country.timezoneId
    profile.category = { ...profile.category, languageFamily: country.languageFamily }
    return profile
  }
  const profile = AUTOMATIC_BROWSER_PROFILES.find((candidate) => candidate.id === os + '-' + countryCode)
  if (!profile) throw new Error('Unsupported automatic browser country or OS')
  return structuredClone(profile)
}
