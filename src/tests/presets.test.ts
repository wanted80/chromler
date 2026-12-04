import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS,
  parseBrowserFingerprintProfilePresets,
  type BrowserFingerprintProfilePreset,
} from '../browser-profiles/presets.ts'

function createValidPreset(overrides: Partial<BrowserFingerprintProfilePreset> = {}): BrowserFingerprintProfilePreset {
  return {
    id: 'windows-us-east-1920',
    label: 'Windows desktop • en-US • America/New_York • 1920x1080',
    locale: 'en-US',
    navigatorPlatform: 'Win32',
    timezoneId: 'America/New_York',
    category: {
      osFamily: 'windows',
      region: 'north-america',
      languageFamily: 'english',
    },
    userAgent: {
      architecture: 'x86',
      bitness: '64',
      mobile: false,
      model: '',
      platform: 'Windows',
      platformToken: 'Windows NT 10.0; Win64; x64',
      platformVersion: '10.0.0',
      wow64: false,
    },
    viewport: {
      width: 1920,
      height: 1080,
      deviceScaleFactor: 1,
    },
    webgl: {
      vendor: 'Google Inc. (Intel)',
      renderer: 'ANGLE (Intel, Intel(R) UHD Graphics 630 Direct3D11 vs_5_0 ps_5_0, D3D11)',
    },
    ...overrides,
  }
}

await test('default browser fingerprint profile presets load from JSON and expose categories', () => {
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.length >= 22)
  assert.ok(
    DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.every((preset) => {
      return (
        preset.category.osFamily.length > 0 &&
        preset.category.region.length > 0 &&
        preset.category.languageFamily.length > 0 &&
        preset.webgl.vendor.length > 0 &&
        preset.webgl.renderer.length > 0
      )
    }),
  )
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.some((preset) => preset.category.region === 'asia-pacific'))
  assert.ok(DEFAULT_BROWSER_FINGERPRINT_PROFILE_PRESETS.some((preset) => preset.category.languageFamily === 'romance'))
})

await test('preset validation rejects impossible desktop hints, display geometry, GPU pairs, and reserved ids', () => {
  for (const userAgent of [
    { ...createValidPreset().userAgent, platformToken: 'Windows NT 11.0; Win64; x64' },
    { ...createValidPreset().userAgent, mobile: true },
    { ...createValidPreset().userAgent, model: 'Phone' },
    { ...createValidPreset().userAgent, architecture: 'unknown' },
    { ...createValidPreset().userAgent, platformVersion: 'Windows 11' },
  ]) {
    assert.throws(() => parseBrowserFingerprintProfilePresets([createValidPreset({ userAgent })]), /Client Hints/)
  }
  assert.throws(
    () => parseBrowserFingerprintProfilePresets([createValidPreset({ screen: { width: 1920, height: 1080 } })]),
    /screen must contain/,
  )
  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        createValidPreset({ webgl: { ...createValidPreset().webgl, vendor: 'Google Inc. (AMD)' } }),
      ]),
    /vendor and renderer disagree/,
  )
  for (const id of ['native', 'random', 'bad id']) {
    assert.throws(() => parseBrowserFingerprintProfilePresets([createValidPreset({ id })]), /reserved preset id/)
  }
})

await test('parseBrowserFingerprintProfilePresets rejects malformed preset collections', () => {
  assert.throws(() => parseBrowserFingerprintProfilePresets({ presets: [] }), /must be an array/i)

  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        {
          ...createValidPreset(),
          category: {
            osFamily: 'linux',
            region: 'europe',
            languageFamily: 'english',
          },
        },
      ]),
    /osFamily/i,
  )

  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        createValidPreset({ id: 'duplicate-preset' }),
        createValidPreset({ id: 'duplicate-preset' }),
      ]),
    /duplicate preset id/i,
  )

  assert.throws(() => {
    const { webgl: _ignoredWebGl, ...presetWithoutWebGl } = createValidPreset()
    parseBrowserFingerprintProfilePresets([presetWithoutWebGl])
  }, /webgl/i)
})

await test('parseBrowserFingerprintProfilePresets rejects category, platform, and webgl mismatches', () => {
  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        createValidPreset({
          category: {
            osFamily: 'macos',
            region: 'north-america',
            languageFamily: 'english',
          },
        }),
      ]),
    /MacIntel/i,
  )

  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        createValidPreset({
          locale: 'fr-FR',
          category: {
            osFamily: 'windows',
            region: 'europe',
            languageFamily: 'english',
          },
        }),
      ]),
    /languageFamily/i,
  )

  assert.throws(
    () =>
      parseBrowserFingerprintProfilePresets([
        createValidPreset({
          webgl: {
            vendor: 'Google Inc. (Apple)',
            renderer: 'ANGLE (Apple, ANGLE Metal Renderer: Apple M2, Unspecified Version)',
          },
        }),
      ]),
    /Direct3D/i,
  )
})
