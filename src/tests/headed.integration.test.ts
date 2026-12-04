import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { test } from 'node:test'
import { createChromlerSession } from '../chromler.ts'
import { getAutomaticBrowserProfile } from '../browser-profiles/automatic.ts'
import { checkBrowserCompatibility } from '../browser-compatibility.ts'
import { parseRuntimeConfig } from '../runtime-config.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'

await test(
  'headed native Chrome keeps its actual OS/GPU and country headers without a headless UA',
  { timeout: 15000 },
  async () => {
    let ua: string | undefined
    let platform: string | undefined
    let language: string | undefined
    const fixture = createServer((request, response) => {
      ua = request.headers['user-agent']
      platform = request.headers['sec-ch-ua-platform'] as string | undefined
      language = request.headers['accept-language']
      response.setHeader('Content-Type', 'text/html')
      response.end(`<!doctype html><main id="data"></main><script>
      const gl=document.createElement('canvas').getContext('webgl');
      const debug=gl.getExtension('WEBGL_debug_renderer_info');
      document.querySelector('#data').textContent=JSON.stringify({
        ua:navigator.userAgent,platform:navigator.platform,language:navigator.language,
        timezone:Intl.DateTimeFormat().resolvedOptions().timeZone,
        vendor:gl.getParameter(debug.UNMASKED_VENDOR_WEBGL),renderer:gl.getParameter(debug.UNMASKED_RENDERER_WEBGL)
      });</script>`)
    })
    await new Promise<void>((resolve) => fixture.listen(0, '127.0.0.1', resolve))
    let session: Awaited<ReturnType<typeof createChromlerSession>> | undefined
    try {
      session = await createChromlerSession({
        fingerprintProfile: getAutomaticBrowserProfile('cz', 'native'),
        headless: false,
        softwareRendering: true,
        runtimeEnvironment: false,
        locale: 'cs-CZ',
        timezone: 'Europe/Prague',
        noSandbox: true,
        networkIdleTimeoutMs: 1,
      })
      const address = fixture.address()
      assert.ok(address && typeof address !== 'string')
      const result = await session.crawl(`http://127.0.0.1:${address.port}/`)
      const data = JSON.parse(result.content.match(/<main id="data">([^<]+)<\/main>/)![1]) as {
        ua: string
        platform: string
        language: string
        timezone: string
        vendor: string
        renderer: string
      }
      assert.equal(data.ua, ua)
      assert.ok(!data.ua.includes('HeadlessChrome'))
      assert.equal(data.platform, result.browserFingerprintProfile.navigator.platform)
      assert.equal(result.browserFingerprintProfile.category.osFamily, 'linux')
      assert.equal(platform, '"Linux"')
      assert.equal(language, 'cs-CZ,cs;q=0.9')
      assert.equal(data.language, 'cs-CZ')
      assert.equal(data.timezone, 'Europe/Prague')
      assert.equal(data.vendor, result.browserFingerprintProfile.webgl.vendor)
      assert.equal(data.renderer, result.browserFingerprintProfile.webgl.renderer)
    } finally {
      await session?.close()
      fixture.closeAllConnections()
      await new Promise<void>((resolve) => fixture.close(() => resolve()))
    }
  },
)

for (const os of ['windows', 'macos', 'native'] as const) {
  await test(
    `headed ${os} passes the native/configured local browser compatibility checks`,
    { timeout: 15000 },
    async () => {
      const config = parseRuntimeConfig(
        JSON.stringify({
          version: 1,
          vpns: {
            browser: { provider: 'airvpn', countries: ['Czech Republic'] },
            http: { provider: 'airvpn', countries: ['Sweden'] },
          },
          chromler: { browser: { headless: false, softwareRendering: true, os } },
        }),
      )
      await checkBrowserCompatibility(
        '/usr/bin/chromium',
        config,
        { ip: '192.0.2.1', country: getBrowserProfileCountry('Czech Republic')! },
        AbortSignal.timeout(10000),
      )
    },
  )
}
