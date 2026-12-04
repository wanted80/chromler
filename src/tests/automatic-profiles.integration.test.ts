// Local compatibility fixtures only. Run inside Docker with --network none.
import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { test } from 'node:test'
import { AUTOMATIC_BROWSER_PROFILES } from '../browser-profiles/automatic.ts'
import { createChromlerSession } from '../chromler.ts'

await test(
  'Chromium renders matching locale, navigator languages, timezone and HTTP language for all 32 profiles',
  { timeout: 180000 },
  async (t) => {
    const site = createServer((request, response) => {
      response.setHeader('Content-Type', 'text/html; charset=utf-8')
      response.end(`<!doctype html><html><body><pre id="identity"></pre><script>
      document.getElementById('identity').textContent = JSON.stringify({
        locale: Intl.DateTimeFormat().resolvedOptions().locale,
        timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        language: navigator.language, languages: navigator.languages,
        header: ${JSON.stringify(request.headers['accept-language'])}
      });
    </script></body></html>`)
    })
    await new Promise<void>((resolve) => site.listen(0, '127.0.0.1', resolve))
    const address = site.address()
    assert.ok(address && typeof address !== 'string')
    try {
      for (const profile of AUTOMATIC_BROWSER_PROFILES) {
        await t.test(profile.id, async () => {
          const session = await createChromlerSession({
            fingerprintProfile: profile,
            retries: 0,
            networkIdleTimeoutMs: 1,
            runtimeEnvironment: false,
            noSandbox: true,
            executablePath: '/usr/bin/chromium',
          })
          try {
            const result = await session.crawl(`http://127.0.0.1:${address.port}/`, { expectedSelector: '#identity' })
            const raw = result.content.match(/<pre id="identity">([^<]+)<\/pre>/)?.[1]
            assert.ok(raw)
            const actual = JSON.parse(raw) as {
              locale: string
              timezone: string
              language: string
              languages: string[]
              header: string
            }
            assert.equal(actual.language, profile.locale)
            assert.deepEqual(actual.languages, profile.navigator.languages)
            assert.equal(actual.locale, profile.locale)
            assert.equal(
              new Intl.DateTimeFormat('en', { timeZone: actual.timezone }).resolvedOptions().timeZone,
              new Intl.DateTimeFormat('en', { timeZone: profile.timezoneId }).resolvedOptions().timeZone,
            )
            assert.equal(actual.header, profile.locale + ',' + profile.locale.split('-')[0] + ';q=0.9')
            assert.equal(result.browserFingerprintProfile.id, profile.id)
          } finally {
            await session.close()
          }
        })
      }
    } finally {
      site.closeAllConnections()
      await new Promise<void>((resolve) => site.close(() => resolve()))
    }
  },
)
