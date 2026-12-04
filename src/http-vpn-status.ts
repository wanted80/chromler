import { httpStatusDefaults } from './operational-settings.ts'
import { Resolver } from 'node:dns/promises'
import { Agent, createServer, request as httpRequest } from 'node:http'
import { getBrowserProfileCountry } from './browser-profiles/countries.ts'
import { WorkerError } from './worker-policy.ts'

export type HttpVpnStatus = { healthy: true; exitIp: string; country: string; countryCode: string }

/** Only the fixed Compose service name uses Docker DNS; crawl destinations still use VPN DNS. */
export async function resolveHttpVpn(timeoutMs = httpStatusDefaults.dnsTimeoutMs): Promise<string> {
  const resolver = new Resolver({ timeout: timeoutMs, tries: 1 })
  resolver.setServers(['127.0.0.11'])
  const [address] = await resolver.resolve4('http-vpn')
  if (!address || !/^(?:10\.|172\.(?:1[6-9]|2\d|3[01])\.|192\.168\.)/.test(address))
    throw new Error('HTTP VPN service address unavailable')
  return address
}

/** Fixed local reads, bounded bodies and total deadlines; no redirects, proxies or external lookups. */
export function localRead(address: string, port: number, path: string, timeoutMs: number): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const agent = new Agent({ proxyEnv: {}, keepAlive: false })
    const call = httpRequest(
      { host: address, port, path, agent, signal: AbortSignal.timeout(timeoutMs) },
      (response) => {
        const chunks: Buffer[] = []
        let size = 0
        response.on('error', reject)
        if (response.statusCode !== 200) {
          response.destroy()
          reject(new Error('HTTP VPN local service unavailable'))
          return
        }
        response.on('data', (chunk: Buffer) => {
          size += chunk.length
          if (size > 4096) call.destroy(new Error('HTTP VPN response exceeded limit'))
          else chunks.push(chunk)
        })
        response.on('end', () => {
          try {
            const value: unknown = port === 9999 ? true : JSON.parse(Buffer.concat(chunks).toString('utf8'))
            resolve(value)
          } catch {
            reject(new Error('HTTP VPN metadata unavailable'))
          }
        })
      },
    )
    call.on('error', reject)
    call.once('close', () => agent.destroy())
    call.end()
  })
}

/** Reuse browser country names/casing, without limiting HTTP to countries with browser profiles. */
export function httpVpnCountry(value: string): { name: string; code: string } | undefined {
  const known = getBrowserProfileCountry(value)
  if (known) return { name: known.name, code: known.code }
  const normalized = value.trim().replace(/\s+/g, ' ').toLowerCase()
  const aliases: Record<string, string> = {
    'united states of america': 'us',
    'hong kong': 'hk',
    'bosnia and herzegovina': 'ba',
    bosnia: 'ba',
    turkey: 'tr',
  }
  const names = new Intl.DisplayNames(['en'], { type: 'region', fallback: 'none' })
  for (let first = 65; first <= 90; first++) {
    for (let second = 65; second <= 90; second++) {
      const code = String.fromCharCode(first, second)
      if (code === 'ZZ') continue
      const name = names.of(code)
      if (name && [code.toLowerCase(), name.toLowerCase()].includes(aliases[normalized] ?? normalized))
        return { name, code: code.toLowerCase() }
    }
  }
  return undefined
}

export function createHttpVpnStatusServer(check: () => Promise<HttpVpnStatus>, timing = httpStatusDefaults) {
  const server = createServer((request, response) => {
    response.setHeader('Content-Type', 'application/json; charset=utf-8')
    response.setHeader('Cache-Control', 'no-store')
    response.setHeader('X-Content-Type-Options', 'nosniff')
    void (async () => {
      if (
        !/^(?:localhost|127\.0\.0\.1|\[::1\])(?::\d{1,5})?$/i.test(request.headers.host ?? '') ||
        request.headers.origin !== undefined ||
        ['cross-site', 'same-site'].includes(request.headers['sec-fetch-site'] as string)
      )
        throw new WorkerError('LOCAL_CLIENT_REQUIRED', 'Use this service from a local server-side client', 403)
      if (request.method !== 'GET' || request.url !== '/status')
        throw new WorkerError('NOT_FOUND', 'Unknown endpoint', 404)
      const { healthy, exitIp, country, countryCode } = await check()
      if (!response.destroyed) response.end(JSON.stringify({ healthy, exitIp, country, countryCode }))
    })().catch((error: unknown) => {
      if (response.destroyed) return
      const failure =
        error instanceof WorkerError ? error : new WorkerError('VPN_UNAVAILABLE', 'HTTP VPN status unavailable')
      if (failure.retryAfterMs !== null) response.setHeader('Retry-After', Math.ceil(failure.retryAfterMs / 1000))
      response.writeHead(failure.status).end(
        JSON.stringify({
          error: {
            code: failure.code,
            message: failure.message,
            retryAfterMs: failure.retryAfterMs,
          },
        }),
      )
    })
  })
  server.maxConnections = 40
  server.headersTimeout = timing.headersTimeoutMs
  server.requestTimeout = timing.requestTimeoutMs
  server.keepAliveTimeout = timing.keepAliveTimeoutMs
  return server
}
