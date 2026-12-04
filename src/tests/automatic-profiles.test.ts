import assert from 'node:assert/strict'
import { test } from 'node:test'
import {
  AUTOMATIC_BROWSER_PROFILES,
  getAutomaticBrowserProfile,
  type AutomaticBrowserOs,
} from '../browser-profiles/automatic.ts'
import { BROWSER_PROFILE_COUNTRIES, getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import {
  getBrowserUserAgentOverride,
  getBrowserFingerprintProfileById,
  DEFAULT_BROWSER_FINGERPRINT_PROFILE_ID,
} from '../browser-profiles/profiles.ts'
import {
  DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS,
  parseBrowserFingerprintProfilePresets,
} from '../browser-profiles/presets.ts'

await test('all 32 automatic profiles compose the requested country settings and existing hardware templates', () => {
  assert.equal(BROWSER_PROFILE_COUNTRIES.length, 16)
  assert.equal(AUTOMATIC_BROWSER_PROFILES.length, 32)
  assert.equal(new Set(AUTOMATIC_BROWSER_PROFILES.map((profile) => profile.id)).size, 32)
  const locales = [
    'de-AT',
    'nl-BE',
    'bg-BG',
    'cs-CZ',
    'et-EE',
    'de-DE',
    'en-IE',
    'lv-LV',
    'nl-NL',
    'nb-NO',
    'ro-RO',
    'sr-RS',
    'es-ES',
    'sv-SE',
    'de-CH',
    'en-GB',
  ]
  assert.deepEqual(
    BROWSER_PROFILE_COUNTRIES.map((country) => country.locale),
    locales,
  )
  for (const country of BROWSER_PROFILE_COUNTRIES) {
    assert.equal(getAutomaticBrowserProfile(country.code).id, 'windows-' + country.code)
    for (const os of ['windows', 'macos'] as const) {
      const profile = getAutomaticBrowserProfile(country.code, os)
      const template = getBrowserFingerprintProfileById(os === 'windows' ? 'windows11-nl-1920' : 'macos-nl-1440')!
      assert.equal(profile.id, os + '-' + country.code)
      assert.equal(profile.locale, country.locale)
      assert.equal(profile.timezoneId, country.timezoneId)
      assert.equal(profile.category.osFamily, os)
      assert.equal(profile.category.languageFamily, country.languageFamily)
      assert.equal(profile.category.region, 'europe')
      assert.equal(profile.navigator.language, country.locale)
      assert.deepEqual(profile.navigator.languages, [country.locale, country.locale.split('-')[0]])
      assert.equal(
        getBrowserUserAgentOverride(profile, 'Chrome/149.0.1.2').acceptLanguage,
        profile.navigator.languages.join(','),
      )
      assert.deepEqual(Intl.getCanonicalLocales(profile.locale), [profile.locale])
      assert.doesNotThrow(() => new Intl.DateTimeFormat(profile.locale, { timeZone: profile.timezoneId }).format(0))
      for (const key of ['screen', 'window', 'viewport', 'userAgent', 'webgl'] as const)
        assert.deepEqual(profile[key], template[key])
      // The parser must reject a language category inconsistent with each new locale.
      assert.throws(
        () =>
          parseBrowserFingerprintProfilePresets([
            {
              ...DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS[0],
              locale: country.locale,
              category: { ...profile.category, languageFamily: 'japanese' },
            },
          ]),
        /languageFamily/,
      )
    }
  }
  assert.throws(() => getAutomaticBrowserProfile('us'))
  const native = getAutomaticBrowserProfile('nl', 'native')
  assert.equal(native.native, true)
  assert.equal(native.id, 'native-nl')
  assert.equal(native.locale, 'nl-NL')
  assert.equal(native.timezoneId, 'Europe/Amsterdam')
  assert.throws(() => getAutomaticBrowserProfile('nl', 'random' as AutomaticBrowserOs))
  assert.equal(DEFAULT_BROWSER_FINGERPRINT_PROFILE_ID, 'windows11-nl-1920')
  assert.equal(getBrowserFingerprintProfileById('native')?.native, true)
  const first = getAutomaticBrowserProfile('nl')
  first.navigator.languages.push('en')
  assert.deepEqual(getAutomaticBrowserProfile('nl').navigator.languages, ['nl-NL', 'nl'])
})

await test('country names, codes and explicit aliases normalize without accepting partial matches', () => {
  for (const country of BROWSER_PROFILE_COUNTRIES) {
    for (const name of [country.name, country.code, ...(country.aliases ?? [])])
      assert.equal(
        getBrowserProfileCountry('  ' + name.toUpperCase().replaceAll(' ', '   ') + '  ')?.code,
        country.code,
      )
  }
  for (const unknown of ['', 'United', 'England', 'Europe', 'United States', 'NL Netherlands'])
    assert.equal(getBrowserProfileCountry(unknown), undefined)
})
