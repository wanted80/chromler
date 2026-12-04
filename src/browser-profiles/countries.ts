import type { BrowserProfileLanguageFamily } from './presets.ts'

export type BrowserProfileCountry = {
  code: string
  name: string
  locale: string
  timezoneId: string
  languageFamily: BrowserProfileLanguageFamily
  aliases?: readonly string[]
}

// Explicit locale defaults, including multilingual countries. Transport selection stays in Gluetun.
export const BROWSER_PROFILE_COUNTRIES: readonly BrowserProfileCountry[] = [
  { code: 'at', name: 'Austria', locale: 'de-AT', timezoneId: 'Europe/Vienna', languageFamily: 'germanic' },
  { code: 'be', name: 'Belgium', locale: 'nl-BE', timezoneId: 'Europe/Brussels', languageFamily: 'germanic' },
  { code: 'bg', name: 'Bulgaria', locale: 'bg-BG', timezoneId: 'Europe/Sofia', languageFamily: 'slavic' },
  {
    code: 'cz',
    name: 'Czech Republic',
    locale: 'cs-CZ',
    timezoneId: 'Europe/Prague',
    languageFamily: 'slavic',
    aliases: ['Czechia'],
  },
  { code: 'ee', name: 'Estonia', locale: 'et-EE', timezoneId: 'Europe/Tallinn', languageFamily: 'uralic' },
  { code: 'de', name: 'Germany', locale: 'de-DE', timezoneId: 'Europe/Berlin', languageFamily: 'germanic' },
  { code: 'ie', name: 'Ireland', locale: 'en-IE', timezoneId: 'Europe/Dublin', languageFamily: 'english' },
  { code: 'lv', name: 'Latvia', locale: 'lv-LV', timezoneId: 'Europe/Riga', languageFamily: 'baltic' },
  {
    code: 'nl',
    name: 'Netherlands',
    locale: 'nl-NL',
    timezoneId: 'Europe/Amsterdam',
    languageFamily: 'germanic',
    aliases: ['The Netherlands'],
  },
  { code: 'no', name: 'Norway', locale: 'nb-NO', timezoneId: 'Europe/Oslo', languageFamily: 'germanic' },
  { code: 'ro', name: 'Romania', locale: 'ro-RO', timezoneId: 'Europe/Bucharest', languageFamily: 'romance' },
  { code: 'rs', name: 'Serbia', locale: 'sr-RS', timezoneId: 'Europe/Belgrade', languageFamily: 'slavic' },
  { code: 'es', name: 'Spain', locale: 'es-ES', timezoneId: 'Europe/Madrid', languageFamily: 'romance' },
  { code: 'se', name: 'Sweden', locale: 'sv-SE', timezoneId: 'Europe/Stockholm', languageFamily: 'germanic' },
  { code: 'ch', name: 'Switzerland', locale: 'de-CH', timezoneId: 'Europe/Zurich', languageFamily: 'germanic' },
  {
    code: 'gb',
    name: 'United Kingdom',
    locale: 'en-GB',
    timezoneId: 'Europe/London',
    languageFamily: 'english',
    aliases: ['UK', 'Great Britain', 'United Kingdom of Great Britain and Northern Ireland'],
  },
]

export function getBrowserProfileCountry(value: string): BrowserProfileCountry | undefined {
  const normalized = value.trim().replace(/\s+/g, ' ').toLowerCase()
  return BROWSER_PROFILE_COUNTRIES.find((country) =>
    [country.code, country.name, ...(country.aliases ?? [])].some((name) => name.toLowerCase() === normalized),
  )
}
