import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  createCrawlOptions,
  DEFAULT_BLOCKED_RESOURCE_TYPES,
  DEFAULT_BROWSER_FINGERPRINT_PROFILE,
  DEFAULT_BROWSER_FINGERPRINT_PROFILES,
  DEFAULT_BROWSER_LAUNCH_ARGS,
  DEFAULT_NETWORK_IDLE_TIMEOUT_MS,
  DEFAULT_WEBGL_RENDERER,
  DEFAULT_WEBGL_VENDOR,
  type BrowserFingerprintProfile,
  DEFAULT_VIEWPORT,
  formatCliRuntimeVersion,
  getBrowserLaunchArgs,
  getCliVersion,
  getBrowserRuntimeInfoParts,
  getBrowserUserAgentOverride,
  getBrowserWebGlProfile,
  getDefaultBrowserFingerprintProfile,
  isBrowserVersionFlag,
  isChromlerOption,
  isHelpFlag,
  isVersionFlag,
  parseArguments,
  parseCliArguments,
  parsePositiveInteger,
  parseProxyServer,
  validateTargetUrl,
} from '../chromler.ts'

await test('flag helpers recognize supported flags', () => {
  assert.equal(isHelpFlag('-h'), true)
  assert.equal(isHelpFlag('--help'), true)
  assert.equal(isVersionFlag('-v'), true)
  assert.equal(isVersionFlag('--version'), true)
  assert.equal(isBrowserVersionFlag('--browser-version'), true)
  assert.equal(isChromlerOption('--timeout=1500'), true)
  assert.equal(isChromlerOption('--proxy=socks5://127.0.0.1:1080'), true)
  assert.equal(isChromlerOption('--wat'), false)
})

await test('parseCliArguments separates flags, options, target url, and extra positionals', () => {
  const parsedCliArguments = parseCliArguments([
    '--browser-version',
    '--fingerprint-profile=windows-us-east-1920',
    '--proxy=socks5://127.0.0.1:1080',
    'https://example.com',
    '--version',
    'extra-arg',
    '--mystery',
  ])

  assert.equal(parsedCliArguments.browserVersionRequested, true)
  assert.equal(parsedCliArguments.cliVersionRequested, true)
  assert.deepEqual(parsedCliArguments.optionArgs, [
    '--fingerprint-profile=windows-us-east-1920',
    '--proxy=socks5://127.0.0.1:1080',
  ])
  assert.equal(parsedCliArguments.targetUrl, 'https://example.com')
  assert.deepEqual(parsedCliArguments.extraPositionals, ['extra-arg'])
  assert.deepEqual(parsedCliArguments.unknownFlags, ['--mystery'])
})

await test('parsePositiveInteger falls back for missing or invalid values', () => {
  assert.equal(parsePositiveInteger(undefined, 42), 42)
  assert.equal(parsePositiveInteger('17', 42), 17)
  assert.equal(parsePositiveInteger('-2', 42), 42)
  assert.equal(parsePositiveInteger('abc', 42), 42)
  assert.equal(parsePositiveInteger('17abc', 42), 42)
  assert.equal(parsePositiveInteger('1.5', 42), 42)
  assert.equal(parsePositiveInteger('9007199254740992', 42), 42)
})

await test('parseProxyServer validates and normalizes supported proxy urls', () => {
  assert.equal(parseProxyServer(undefined), null)
  assert.equal(parseProxyServer(' socks5://127.0.0.1:1080 '), 'socks5://127.0.0.1:1080')
  assert.equal(parseProxyServer('http://127.0.0.1:80'), 'http://127.0.0.1/')
  assert.equal(parseProxyServer('https://proxy.example:443'), 'https://proxy.example/')

  assert.throws(() => parseProxyServer('ftp://127.0.0.1:1080'), /supports only/)
  assert.throws(() => parseProxyServer('socks5://127.0.0.1'), /hostname and port/)
  assert.throws(() => parseProxyServer('not-a-url'), /must be a valid URL/)
  assert.throws(() => parseProxyServer('socks5://user:secret@127.0.0.1:1080'), /embedded credentials/)
  assert.throws(() => parseProxyServer('http://user:secret@127.0.0.1:8080'), /embedded credentials/)
  assert.throws(() => parseProxyServer('http://127.0.0.1:8080/path'), /path, query, or fragment/)
  assert.throws(() => parseProxyServer('http://127.0.0.1:8080?token=secret'), /path, query, or fragment/)
})

await test('parseArguments applies defaults and option overrides', () => {
  const defaultOptions = parseArguments([])
  assert.deepEqual([...defaultOptions.blockedResourceTypes], DEFAULT_BLOCKED_RESOURCE_TYPES)
  assert.ok(defaultOptions.browserFingerprintProfile.id.length > 0)
  assert.equal(defaultOptions.pageLoadTimeoutMs, 60000)
  assert.equal(defaultOptions.networkIdleTimeoutMs, DEFAULT_NETWORK_IDLE_TIMEOUT_MS)
  assert.equal(defaultOptions.retries, 1)
  assert.equal(defaultOptions.proxyServer, null)

  const customOptions = parseArguments([
    '--timeout=2000',
    '--retries=3',
    '--block-resources=image,font',
    '--fingerprint-profile=windows-us-east-1920',
    '--proxy=http://127.0.0.1:8080',
  ])

  assert.deepEqual([...customOptions.blockedResourceTypes], ['image', 'font'])
  assert.equal(customOptions.browserFingerprintProfile.id, 'windows-us-east-1920')
  assert.equal(customOptions.pageLoadTimeoutMs, 2000)
  assert.equal(customOptions.networkIdleTimeoutMs, 2000)
  assert.equal(customOptions.retries, 3)
  assert.equal(customOptions.proxyServer, 'http://127.0.0.1:8080/')

  for (const option of ['--timeout=abc', '--timeout=', '--retries=1.5', '--retries=-1', '--proxy=']) {
    assert.throws(() => parseArguments([option]))
  }
  assert.equal(parseArguments(['--timeout=0']).networkIdleTimeoutMs, DEFAULT_NETWORK_IDLE_TIMEOUT_MS)
})

await test('createCrawlOptions normalizes programmatic crawl options', () => {
  const normalizedOptions = createCrawlOptions({
    blockedResourceTypes: [' image ', 'font', ''],
    pageLoadTimeoutMs: 2000,
    proxyServer: ' http://127.0.0.1:8080 ',
    retries: 3,
  })

  assert.deepEqual([...normalizedOptions.blockedResourceTypes], ['image', 'font'])
  assert.ok(normalizedOptions.browserFingerprintProfile.id.length > 0)
  assert.equal(normalizedOptions.pageLoadTimeoutMs, 2000)
  assert.equal(normalizedOptions.networkIdleTimeoutMs, 2000)
  assert.equal(normalizedOptions.proxyServer, 'http://127.0.0.1:8080/')
  assert.equal(normalizedOptions.retries, 3)

  assert.throws(() => createCrawlOptions({ pageLoadTimeoutMs: -1 }), /pageLoadTimeoutMs/)
  assert.throws(() => createCrawlOptions({ retries: -1 }), /retries/)
})

await test('browser fingerprint profile selection supports a stable default and explicit ids', () => {
  const firstDefaultOptions = createCrawlOptions()
  const secondDefaultOptions = createCrawlOptions()
  assert.equal(firstDefaultOptions.browserFingerprintProfile.id, secondDefaultOptions.browserFingerprintProfile.id)
  assert.equal(
    firstDefaultOptions.browserFingerprintProfile.id,
    process.env.CHROMLER_FINGERPRINT_PROFILE ?? DEFAULT_BROWSER_FINGERPRINT_PROFILE.id,
  )

  const explicitOptions = createCrawlOptions({ fingerprintProfileId: 'windows-us-east-1920' })
  assert.equal(explicitOptions.browserFingerprintProfile.id, 'windows-us-east-1920')

  assert.throws(
    () => createCrawlOptions({ fingerprintProfileId: 'definitely-missing' }),
    /Unknown fingerprint profile id/,
  )
  assert.throws(
    () =>
      createCrawlOptions({
        fingerprintProfile: DEFAULT_BROWSER_FINGERPRINT_PROFILE,
        fingerprintProfileId: 'windows-us-east-1920',
      }),
    /Use either fingerprintProfile or fingerprintProfileId/,
  )
})

await test('browser launch args include the Chromler defaults and optional proxy flag', () => {
  const defaultOptions = parseArguments([])
  const defaultLaunchArgs = getBrowserLaunchArgs(defaultOptions)
  assert.deepEqual(defaultLaunchArgs, [
    ...DEFAULT_BROWSER_LAUNCH_ARGS,
    ...(defaultOptions.noSandbox ? ['--no-sandbox', '--disable-setuid-sandbox'] : []),
    `--lang=${defaultOptions.browserFingerprintProfile.navigator.language}`,
    `--window-size=${defaultOptions.browserFingerprintProfile.window.outerWidth},${defaultOptions.browserFingerprintProfile.window.outerHeight}`,
  ])

  const proxiedLaunchArgs = getBrowserLaunchArgs(parseArguments(['--proxy=socks5://127.0.0.1:1080']))
  assert.ok(proxiedLaunchArgs.includes('--proxy-server=socks5://127.0.0.1:1080'))
  assert.ok(proxiedLaunchArgs.includes('--force-webrtc-ip-handling-policy=disable_non_proxied_udp'))
  assert.ok(proxiedLaunchArgs.includes('--proxy-bypass-list=<-loopback>'))
  assert.ok(proxiedLaunchArgs.includes('--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1'))
  assert.equal(getBrowserLaunchArgs(createCrawlOptions({ noSandbox: false })).includes('--no-sandbox'), false)
  assert.ok(getBrowserLaunchArgs(parseArguments(['--no-sandbox'])).includes('--no-sandbox'))
})

await test('browser launch args can be tailored to a selected fingerprint profile', () => {
  const alternativeProfile = DEFAULT_BROWSER_FINGERPRINT_PROFILES.find(
    (profile: BrowserFingerprintProfile) => profile.locale === 'en-GB',
  )

  assert.ok(alternativeProfile)
  assert.ok(getBrowserLaunchArgs(parseArguments([]), alternativeProfile).includes('--lang=en-GB'))
})

await test('browser user-agent override follows the selected preset family', () => {
  const macProfile = DEFAULT_BROWSER_FINGERPRINT_PROFILES.find(
    (profile: BrowserFingerprintProfile) => profile.navigator.platform === 'MacIntel',
  )

  assert.ok(macProfile)

  const macOverride = getBrowserUserAgentOverride(macProfile, 'Chrome/148.0.7778.178')
  assert.equal(macOverride.platform, 'MacIntel')
  assert.equal(macOverride.userAgentMetadata.architecture, 'arm')
  assert.equal(macOverride.userAgentMetadata.platform, 'macOS')
  assert.match(macOverride.userAgent, /Macintosh; Intel Mac OS X 10_15_7/)
})

await test('browser webgl fingerprint defaults stay stable without the stealth plugin', () => {
  assert.deepEqual(getBrowserWebGlProfile(DEFAULT_BROWSER_FINGERPRINT_PROFILE), {
    renderer: DEFAULT_WEBGL_RENDERER,
    vendor: DEFAULT_WEBGL_VENDOR,
  })
})

await test('browser webgl fingerprints stay aligned with the selected OS family', () => {
  const windowsWebGlVendors = new Set(
    DEFAULT_BROWSER_FINGERPRINT_PROFILES.filter((profile) => profile.category.osFamily === 'windows').map(
      (profile) => getBrowserWebGlProfile(profile).vendor,
    ),
  )
  const macProfiles = DEFAULT_BROWSER_FINGERPRINT_PROFILES.filter((profile) => profile.category.osFamily === 'macos')

  assert.deepEqual([...windowsWebGlVendors].toSorted(), [
    'Google Inc. (AMD)',
    'Google Inc. (Intel)',
    'Google Inc. (NVIDIA)',
  ])
  assert.ok(
    macProfiles.every((profile) => {
      const webglProfile = getBrowserWebGlProfile(profile)
      return /Apple/.test(webglProfile.vendor) && /Metal Renderer/.test(webglProfile.renderer)
    }),
  )
})

await test('browser runtime info parsing prefers executable path for browser family', () => {
  assert.deepEqual(getBrowserRuntimeInfoParts('Chrome/148.0.7778.178', '/usr/bin/chromium'), {
    executablePath: '/usr/bin/chromium',
    name: 'Chromium',
    version: '148.0.7778.178',
    versionString: 'Chrome/148.0.7778.178',
  })

  assert.equal(
    formatCliRuntimeVersion(getBrowserRuntimeInfoParts('HeadlessChrome/149.1.2.3', '/opt/google/chrome')),
    `${getCliVersion()} (Chrome 149.1.2.3)`,
  )
})

await test('browser fingerprint profile stays internally consistent with the viewport', () => {
  const browserFingerprintProfile = getDefaultBrowserFingerprintProfile(DEFAULT_VIEWPORT)

  assert.deepEqual(browserFingerprintProfile, DEFAULT_BROWSER_FINGERPRINT_PROFILE)
  assert.ok(browserFingerprintProfile.id.length > 0)
  assert.ok(browserFingerprintProfile.label.length > 0)
  assert.equal(browserFingerprintProfile.locale, 'en-GB')
  assert.equal(browserFingerprintProfile.navigator.platform, 'Win32')
  assert.equal(browserFingerprintProfile.navigator.vendor, 'Google Inc.')
  assert.deepEqual(browserFingerprintProfile.navigator.languages, ['en-GB', 'en'])
  assert.equal(browserFingerprintProfile.timezoneId, 'Europe/Amsterdam')
  assert.equal(browserFingerprintProfile.userAgent.platform, 'Windows')
  assert.equal(browserFingerprintProfile.screen.width, DEFAULT_VIEWPORT.width)
  assert.equal(browserFingerprintProfile.viewport.width, DEFAULT_VIEWPORT.width)
  assert.equal(browserFingerprintProfile.window.outerWidth, DEFAULT_VIEWPORT.width)
  assert.equal(browserFingerprintProfile.window.outerHeight, browserFingerprintProfile.screen.availHeight)
  assert.ok(browserFingerprintProfile.screen.height >= browserFingerprintProfile.window.outerHeight)
  assert.equal(browserFingerprintProfile.screen.availWidth, browserFingerprintProfile.screen.width)
})

await test('validateTargetUrl accepts valid urls and rejects invalid ones', () => {
  assert.equal(validateTargetUrl('https://example.com'), 'https://example.com/')
  assert.equal(validateTargetUrl('not-a-url'), null)
  assert.equal(validateTargetUrl(undefined), null)
  for (const url of [
    'file:///etc/passwd',
    'data:text/html,test',
    'ftp://example.com',
    'https://user:pass@example.com',
  ]) {
    assert.equal(validateTargetUrl(url), null)
  }
})
