import { readFile } from 'node:fs/promises'
import { fileURLToPath } from 'node:url'
import { parseRuntimeConfig } from './runtime-config.ts'
import { prepareWireguardConfig } from './wireguard.ts'
import { assertIndependentPools, wireguardIdentity } from './vpn-setup.ts'
import { updateDefaults } from './operational-settings.ts'

/** Generate the installer's minimal config using the same validation as the worker. */
export function installationConfig(args: string[], browserCredential: string, httpCredential?: string): string {
  if (args.length !== 5) throw new Error('Expected browser provider/country, HTTP enabled/provider/country')
  const [provider, country, httpEnabled, httpProvider, httpCountry] = args
  if (!['true', 'false'].includes(httpEnabled)) throw new Error('HTTP enabled must be true or false')
  const { enabled, automatic, weekday, time, timezone, windowMs } = updateDefaults
  const source =
    JSON.stringify(
      {
        version: 1,
        vpns: {
          browser: { provider, countries: [country] },
          http: { provider: httpProvider, countries: [httpCountry], enabled: httpEnabled === 'true' },
        },
        chromler: { browserUpdates: { enabled, automatic, weekday, time, timezone, windowMs } },
      },
      null,
      2,
    ) + '\n'
  const config = parseRuntimeConfig(source)
  prepareWireguardConfig(browserCredential, config.vpns.browser.provider)
  if (config.vpns.http.enabled) {
    const credential = httpCredential ?? browserCredential
    prepareWireguardConfig(credential, config.vpns.http.provider)
    assertIndependentPools(
      { version: 2, ...config.vpns.browser, identity: wireguardIdentity(browserCredential) },
      { version: 2, ...config.vpns.http, identity: wireguardIdentity(credential) },
    )
  }
  return source
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {
    const args = process.argv.slice(2)
    const browser = await readFile('/install/secrets/wireguard.conf', 'utf8')
    const http = args[2] === 'true' ? await readFile('/install/secrets/http-wireguard.conf', 'utf8') : undefined
    process.stdout.write(installationConfig(args, browser, http))
  } catch (error) {
    console.error(error instanceof Error ? error.message : 'Installation configuration is invalid')
    process.exitCode = 1
  }
}
