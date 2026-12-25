import { createServer } from 'node:http'
import { type Browser } from 'puppeteer'
import { launchChrome } from './browser-launch.ts'
import { createChromlerSession } from './chromler.ts'
import { getAutomaticBrowserProfile } from './browser-profiles/automatic.ts'
import { type BrowserVpnExit } from './vpn-metadata.ts'
import { type RuntimeConfig } from './runtime-config.ts'

type Observed = {
  ua: string
  locale: string
  timezone: string
  rendered: boolean
  webgl: boolean
  headers: { ua: string; language: string; hints: string }
  hints: { platform?: string; fullVersionList?: { brand: string; version: string }[] } | null
}

/** Compare unmodified Chrome and the configured profile on a loopback fixture only. */
export async function checkBrowserCompatibility(
  executablePath: string,
  config: RuntimeConfig,
  exit: BrowserVpnExit,
  external: AbortSignal,
): Promise<void> {
  const deadline = Date.now() + config.chromler.browserUpdates.compatibilityTimeoutMs
  const signal = AbortSignal.any([external, AbortSignal.timeout(config.chromler.browserUpdates.compatibilityTimeoutMs)])
  const remaining = (duration: number) => Math.max(1, Math.min(duration, deadline - Date.now()))
  const fixture = createServer((request, response) => {
    const headers = JSON.stringify({
      ua: request.headers['user-agent'] ?? '',
      language: request.headers['accept-language'] ?? '',
      hints: request.headers['sec-ch-ua'] ?? '',
    }).replaceAll('<', '\\u003c')
    response.setHeader('Content-Type', 'text/html')
    response.end(`<!doctype html><title>Browser compatibility</title><main id="result"></main><script>
      (async () => {
        const canvas = document.createElement('canvas'); const gl = canvas.getContext('webgl');
        const hints = navigator.userAgentData ? await navigator.userAgentData.getHighEntropyValues(['fullVersionList','platform']) : null;
        document.querySelector('#result').textContent = JSON.stringify({
          ua: navigator.userAgent, locale: navigator.language, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
          rendered: document.documentElement.clientWidth > 0 && document.querySelector('#result').getBoundingClientRect().width > 0,
          webgl: !!gl, headers: ${headers}, hints
        });
      })();</script>`)
  })
  fixture.headersTimeout = config.chromler.http.headersTimeoutMs
  fixture.requestTimeout = config.chromler.http.requestTimeoutMs
  fixture.keepAliveTimeout = config.chromler.http.keepAliveTimeoutMs
  await new Promise<void>((resolve, reject) => {
    fixture.once('error', reject)
    fixture.listen(0, '127.0.0.1', () => {
      fixture.off('error', reject)
      resolve()
    })
  })
  try {
    const address = fixture.address()
    if (!address || typeof address === 'string') throw new Error('Local compatibility fixture unavailable')
    const url = `http://127.0.0.1:${address.port}/`
    const configured = getAutomaticBrowserProfile(exit.country.code, config.chromler.browser.os)
    let nativePlatform: string | undefined
    for (const native of [true, false]) {
      signal.throwIfAborted()
      let rawBrowser: Browser | undefined
      let session: Awaited<ReturnType<typeof createChromlerSession>> | undefined
      const abort = () => {
        rawBrowser?.process()?.kill('SIGKILL')
        if (session) session.close().catch(() => undefined)
      }
      signal.addEventListener('abort', abort, { once: true })
      try {
        let content: string
        let version: string
        if (native) {
          rawBrowser = await launchChrome(
            {
              executablePath,
              headless: config.chromler.browser.headless,
              args: ['--no-sandbox', '--disable-setuid-sandbox'],
              timeout: remaining(config.chromler.browser.launchTimeoutMs),
              protocolTimeout: remaining(config.chromler.browser.protocolTimeoutMs),
            },
            configured.screen,
            config.chromler.browser.softwareRendering,
          )
          signal.throwIfAborted()
          const page = await rawBrowser.newPage()
          await page.goto(url, {
            timeout: remaining(config.chromler.navigationTimeoutMs),
            waitUntil: 'domcontentloaded',
          })
          await page.waitForFunction("document.querySelector('#result')?.textContent.length > 0", {
            timeout: remaining(config.chromler.browser.documentTimeoutMs),
          })
          content = await page.content()
          version = (await rawBrowser.version()).split('/').at(-1)!
        } else {
          session = await createChromlerSession({
            executablePath,
            runtimeEnvironment: false,
            noSandbox: true,
            retries: 0,
            timing: {
              ...config.chromler.browser,
              launchTimeoutMs: remaining(config.chromler.browser.launchTimeoutMs),
              protocolTimeoutMs: remaining(config.chromler.browser.protocolTimeoutMs),
            },
            fingerprintProfile: configured,
            headless: config.chromler.browser.headless,
            softwareRendering: config.chromler.browser.softwareRendering,
            locale: configured.native ? configured.locale : undefined,
            timezone: configured.native ? configured.timezoneId : undefined,
          })
          signal.throwIfAborted()
          const result = await session.crawl(url, {
            signal,
            deadlineMs: deadline,
            expectedSelector: '#result',
            onPageReady: (page) =>
              page
                .waitForFunction("document.querySelector('#result')?.textContent.length > 0", {
                  timeout: remaining(config.chromler.browser.documentTimeoutMs),
                })
                .then(() => undefined),
          })
          content = result.content
          version = result.browserRuntimeInfo.version
        }
        const json = content.match(/<main id="result">([^<]+)<\/main>/)?.[1]
        if (!json) throw new Error('Browser fixture did not finish')
        const actual = JSON.parse(json.replaceAll('&quot;', '"').replaceAll('&amp;', '&')) as Observed
        if (native) nativePlatform = actual.hints?.platform
        const major = version.split('.')[0]
        const chromeHints = actual.hints?.fullVersionList?.filter((item) =>
          /^(?:Chromium|Google Chrome)$/.test(item.brand),
        )
        if (
          !actual.ua.includes('Chrome/' + major + '.') ||
          actual.headers.ua !== actual.ua ||
          actual.headers.language.split(/[,;]/)[0].toLowerCase() !== actual.locale.toLowerCase() ||
          !actual.rendered ||
          !actual.webgl ||
          !chromeHints?.length ||
          chromeHints.some((item) => item.version !== version) ||
          !actual.headers.hints.includes('v="' + major + '"') ||
          (!native &&
            (actual.locale !== configured.locale ||
              actual.timezone !== configured.timezoneId ||
              actual.hints?.platform !== (configured.native ? nativePlatform : configured.userAgent.platform)))
        )
          throw new Error('Browser runtime, headers, hints, locale or rendering are incompatible')
      } finally {
        signal.removeEventListener('abort', abort)
        if (rawBrowser) {
          const timer = setTimeout(() => rawBrowser?.process()?.kill('SIGKILL'), config.chromler.browser.closeTimeoutMs)
          try {
            await rawBrowser.close()
          } finally {
            clearTimeout(timer)
          }
        }
        await session?.close()
      }
    }
  } finally {
    fixture.closeAllConnections()
    await new Promise<void>((resolve) => fixture.close(() => resolve()))
  }
}
