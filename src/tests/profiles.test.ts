import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  DEFAULT_BROWSER_FINGERPRINT_PROFILES,
  DEFAULT_VIEWPORT,
  getBrowserFingerprintProfileById,
  getBrowserMajorVersion,
  getBrowserUserAgentOverride,
  getDefaultBrowserFingerprintProfile,
  normalizeBrowserVersion,
  pickRandomBrowserFingerprintProfile,
} from '../browser-profiles/profiles.ts'

await test('curated browser fingerprint profiles are available and uniquely identifiable', () => {
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.length >= 22)

  const ids = DEFAULT_BROWSER_FINGERPRINT_PROFILES.map((profile) => profile.id)
  assert.equal(new Set(ids).size, ids.length)
  assert.equal(DEFAULT_BROWSER_FINGERPRINT_PROFILE.id, 'windows11-nl-1920')
  assert.ok(ids.includes('windows-us-east-1920'))
  assert.ok(ids.includes('macos-us-west-1440'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.navigator.platform === 'Win32'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.navigator.platform === 'MacIntel'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.locale === 'de-DE'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.locale === 'ja-JP'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.locale === 'fr-FR'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.category.region === 'asia-pacific'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => profile.category.languageFamily === 'romance'))
})

await test('every curated browser fingerprint profile is internally consistent', () => {
  for (const profile of DEFAULT_BROWSER_FINGERPRINT_PROFILES) {
    assert.ok(profile.category.osFamily.length > 0)
    assert.ok(profile.category.region.length > 0)
    assert.ok(profile.category.languageFamily.length > 0)
    assert.equal(profile.locale, profile.navigator.language)
    assert.deepEqual(profile.navigator.languages[0], profile.navigator.language)
    assert.equal(profile.navigator.vendor, 'Google Inc.')
    assert.equal(profile.viewport.isMobile, false)
    assert.equal(profile.viewport.hasTouch, false)
    assert.equal(profile.screen.width, profile.viewport.width)
    assert.equal(profile.screen.availWidth, profile.viewport.width)
    assert.equal(profile.window.outerWidth, profile.viewport.width)
    assert.equal(profile.window.outerHeight, profile.screen.availHeight)
    assert.ok(profile.screen.height >= profile.window.outerHeight)
    assert.equal(profile.screen.colorDepth, 24)
    assert.equal(profile.screen.pixelDepth, 24)
    assert.ok(profile.timezoneId.length > 0)
    assert.ok(profile.webgl.vendor.length > 0)
    assert.ok(profile.webgl.renderer.length > 0)

    if (profile.category.osFamily === 'windows') {
      assert.equal(profile.navigator.platform, 'Win32')
      assert.equal(profile.userAgent.platform, 'Windows')
      assert.match(profile.webgl.vendor, /(Intel|AMD|NVIDIA)/)
      assert.match(profile.webgl.renderer, /Direct3D11/)
    }

    if (profile.category.osFamily === 'macos') {
      assert.equal(profile.navigator.platform, 'MacIntel')
      assert.equal(profile.userAgent.platform, 'macOS')
      assert.equal(profile.userAgent.architecture, 'arm')
      assert.match(profile.webgl.vendor, /Apple/)
      assert.match(profile.webgl.renderer, /Metal Renderer/)
    }
  }
})

await test('curated presets keep Windows GPU vendors diverse and macOS GPU vendors Apple-specific', () => {
  const windowsWebGlVendors = new Set(
    DEFAULT_BROWSER_FINGERPRINT_PROFILES.filter((profile) => profile.category.osFamily === 'windows').map(
      (profile) => profile.webgl.vendor,
    ),
  )
  const macosProfiles = DEFAULT_BROWSER_FINGERPRINT_PROFILES.filter((profile) => profile.category.osFamily === 'macos')

  assert.deepEqual([...windowsWebGlVendors].toSorted(), [
    'Google Inc. (AMD)',
    'Google Inc. (Intel)',
    'Google Inc. (NVIDIA)',
  ])
  assert.ok(macosProfiles.every((profile) => profile.webgl.vendor === 'Google Inc. (Apple)'))
})

await test('getDefaultBrowserFingerprintProfile keeps the default locale while adapting the viewport', () => {
  const customProfile = getDefaultBrowserFingerprintProfile({ width: 1280, height: 720 })

  assert.equal(customProfile.id, DEFAULT_BROWSER_FINGERPRINT_PROFILE.id)
  assert.equal(customProfile.locale, DEFAULT_BROWSER_FINGERPRINT_PROFILE.locale)
  assert.equal(customProfile.viewport.width, 1280)
  assert.equal(customProfile.viewport.height, 720)
  assert.equal(customProfile.screen.width, 1280)
  assert.equal(customProfile.window.outerWidth, 1280)
})

await test('browser version helpers normalize runtime versions and build user-agent overrides', () => {
  assert.equal(normalizeBrowserVersion('Chrome/148.0.7778.178'), '148.0.7778.178')
  assert.equal(getBrowserMajorVersion('HeadlessChrome/149.1.2.3'), '149')

  const windowsProfile = DEFAULT_BROWSER_FINGERPRINT_PROFILES.find((profile) => profile.id === 'windows-us-east-1920')
  const macProfile = DEFAULT_BROWSER_FINGERPRINT_PROFILES.find((profile) => profile.id === 'macos-us-west-1440')

  assert.ok(windowsProfile)
  assert.ok(macProfile)

  const windowsOverride = getBrowserUserAgentOverride(windowsProfile, 'Chrome/148.0.7778.178')
  assert.match(windowsOverride.userAgent, /Windows NT 10\.0; Win64; x64/)
  assert.match(windowsOverride.userAgent, /Chrome\/148\.0\.0\.0 /)
  assert.equal(windowsOverride.platform, 'Win32')
  assert.equal(windowsOverride.userAgentMetadata.platform, 'Windows')
  assert.equal(windowsOverride.userAgentMetadata.fullVersion, '148.0.7778.178')

  const windows11Override = getBrowserUserAgentOverride(DEFAULT_BROWSER_FINGERPRINT_PROFILE, 'Chrome/152.0.7977.82')
  assert.match(windows11Override.userAgent, /Windows NT 10\.0; Win64; x64/)
  assert.match(windows11Override.userAgent, /Chrome\/152\.0\.0\.0 /)
  assert.equal(windows11Override.userAgentMetadata.platformVersion, '13.0.0')
  assert.equal(windows11Override.userAgentMetadata.fullVersion, '152.0.7977.82')

  const macOverride = getBrowserUserAgentOverride(macProfile, 'Chrome/148.0.7778.178')
  assert.match(macOverride.userAgent, /Macintosh; Intel Mac OS X 10_15_7/)
  assert.equal(macOverride.platform, 'MacIntel')
  assert.equal(macOverride.userAgentMetadata.architecture, 'arm')
  assert.equal(macOverride.userAgentMetadata.platform, 'macOS')
  assert.equal(macOverride.acceptLanguage, 'en-US,en')
})

await test('getBrowserFingerprintProfileById finds curated profiles and returns undefined for unknown ids', () => {
  const knownProfile = DEFAULT_BROWSER_FINGERPRINT_PROFILES[1]

  assert.deepEqual(getBrowserFingerprintProfileById(knownProfile.id), knownProfile)
  assert.equal(getBrowserFingerprintProfileById('missing-profile'), undefined)
})

await test('pickRandomBrowserFingerprintProfile can be tested deterministically', () => {
  assert.deepEqual(
    pickRandomBrowserFingerprintProfile(() => 0),
    DEFAULT_BROWSER_FINGERPRINT_PROFILES[0],
  )
  assert.deepEqual(
    pickRandomBrowserFingerprintProfile(() => 0.999999),
    DEFAULT_BROWSER_FINGERPRINT_PROFILES[DEFAULT_BROWSER_FINGERPRINT_PROFILES.length - 1],
  )
  assert.deepEqual(
    pickRandomBrowserFingerprintProfile(() => 1),
    DEFAULT_BROWSER_FINGERPRINT_PROFILES[DEFAULT_BROWSER_FINGERPRINT_PROFILES.length - 1],
  )
})

await test('DEFAULT_VIEWPORT mirrors the default browser fingerprint profile viewport', () => {
  assert.deepEqual(DEFAULT_VIEWPORT, DEFAULT_BROWSER_FINGERPRINT_PROFILE.viewport)
})
