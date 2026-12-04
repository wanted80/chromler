import { type Page } from 'puppeteer'

import { type BrowserFingerprintProfile } from './profiles.ts'

/** Read the real runtime; do not advertise Windows/Metal hardware from Linux. */
export async function resolveNativeProfile(
  page: Page,
  template: BrowserFingerprintProfile,
  options?: { locale?: string; timezone?: string; runtimeEnvironment?: boolean },
): Promise<BrowserFingerprintProfile> {
  const actual = (await page.evaluate(`(() => {
    const gl = document.createElement('canvas').getContext('webgl')
    const extension = gl?.getExtension('WEBGL_debug_renderer_info')
    return {
      ua: navigator.userAgent, platform: navigator.platform, vendor: navigator.vendor,
      locale: navigator.language, languages: [...navigator.languages],
      timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
      webgl: { vendor: extension ? gl.getParameter(extension.UNMASKED_VENDOR_WEBGL) : 'unavailable',
        renderer: extension ? gl.getParameter(extension.UNMASKED_RENDERER_WEBGL) : 'unavailable' },
      screen: {width: screen.width, height: screen.height, availWidth: screen.availWidth,
        availHeight: screen.availHeight, availLeft: screen.availLeft, availTop: screen.availTop,
        colorDepth: screen.colorDepth, pixelDepth: screen.pixelDepth},
      window: {outerWidth, outerHeight, screenX, screenY}
    }
  })()`)) as {
    ua: string
    platform: string
    vendor: string
    locale: string
    languages: string[]
    timezone: string
    webgl: BrowserFingerprintProfile['webgl']
    screen: BrowserFingerprintProfile['screen']
    window: BrowserFingerprintProfile['window']
  }
  const osFamily = actual.platform.startsWith('Linux') ? 'linux' : actual.platform === 'Win32' ? 'windows' : 'macos'
  const locale =
    options?.locale ??
    (options?.runtimeEnvironment === false ? undefined : process.env.CHROMLER_LOCALE || undefined) ??
    actual.locale
  const timezoneId =
    options?.timezone ??
    (options?.runtimeEnvironment === false ? undefined : process.env.CHROMLER_TIMEZONE || undefined) ??
    actual.timezone
  Intl.getCanonicalLocales(locale)
  new Intl.DateTimeFormat(locale, { timeZone: timezoneId }).format(0)
  const baseLanguage = locale.split('-')[0]
  return {
    ...template,
    category: { ...template.category, osFamily },
    locale,
    timezoneId,
    navigator: {
      platform: actual.platform,
      vendor: actual.vendor,
      language: locale,
      languages: baseLanguage === locale ? [locale] : [locale, baseLanguage],
    },
    userAgent: {
      architecture: process.arch === 'arm64' ? 'arm' : 'x86',
      bitness: '64',
      mobile: false,
      model: '',
      platform: osFamily === 'linux' ? 'Linux' : osFamily === 'windows' ? 'Windows' : 'macOS',
      platformToken: actual.ua.match(/\(([^)]+)\)/)?.[1] ?? '',
      platformVersion: osFamily === 'linux' ? '' : template.userAgent.platformVersion,
      wow64: false,
    },
    screen: template.screen,
    window: template.window,
    webgl: actual.webgl,
  }
}
