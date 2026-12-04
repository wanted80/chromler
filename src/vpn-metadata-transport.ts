import { parseAppliedVpn } from './applied-vpn.ts'
import { createHash } from 'node:crypto'
import { open, rm } from 'node:fs/promises'
import { Agent, request as httpsRequest } from 'node:https'
import { Readable } from 'node:stream'
import { localRead, resolveHttpVpn } from './http-vpn-status.ts'
import type { RuntimeConfig } from './runtime-config.ts'
import { createTunnelStatus } from './vpn-recovery.ts'
import type { MetadataObservation, VpnRole } from './vpn-metadata.ts'

export const metadataServices = {
  ipify: 'https://api.ipify.org',
  ifconfig: 'https://ifconfig.co/json',
} as const
export type MetadataService = keyof typeof metadataServices

/** Content plus file identity catches atomic replacement, same-IP rewrites and absence. */
export async function readMetadataFile(path: string): Promise<{ text: string; version: string; modifiedNs?: bigint }> {
  try {
    const file = await open(path, 'r')
    try {
      const before = await file.stat({ bigint: true })
      if (before.size > 16384n) throw new Error('VPN evidence exceeded limit')
      const buffer = Buffer.alloc(16385)
      const { bytesRead } = await file.read(buffer, 0, buffer.length, 0)
      const after = await file.stat({ bigint: true })
      const stamp = (stat: typeof before) => [stat.dev, stat.ino, stat.size, stat.mtimeNs, stat.ctimeNs].join(':')
      if (bytesRead > 16384 || stamp(before) !== stamp(after)) throw new Error('VPN evidence changed while reading')
      const text = buffer.subarray(0, bytesRead).toString('utf8')
      return {
        text,
        version: stamp(after) + ':' + createHash('sha256').update(text).digest('hex'),
        modifiedNs: after.mtimeNs,
      }
    } finally {
      await file.close()
    }
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ENOENT') return { text: '', version: 'absent' }
    throw error
  }
}

/** An explicit agent prevents environment proxy bypass and leaves destination DNS to CONNECT. */
export function metadataRequest(url: string, signal: AbortSignal, proxy?: string, ca?: string): Promise<Response> {
  return new Promise((resolve, reject) => {
    const agent = new Agent({ keepAlive: false, proxyEnv: proxy ? { HTTPS_PROXY: proxy, NO_PROXY: '' } : {} })
    const call = httpsRequest(
      url,
      {
        agent,
        family: 4,
        signal,
        ca,
        maxHeaderSize: 16384,
        headers: { Accept: 'application/json', 'User-Agent': 'chromler-vpn-metadata/1' },
      },
      (response) => {
        try {
          const headers = new Headers()
          for (const [key, value] of Object.entries(response.headers)) {
            if (value !== undefined) headers.set(key, Array.isArray(value) ? value.join(', ') : value)
          }
          const status = response.statusCode!
          const bodyless = [204, 205, 304].includes(status)
          if (bodyless) response.resume()
          const body = bodyless ? null : (Readable.toWeb(response) as ReadableStream<Uint8Array>)
          resolve(new Response(body, { status, headers }))
        } catch (error) {
          response.destroy()
          reject(error)
        }
      },
    )
    call.on('error', reject)
    call.once('close', () => agent.destroy())
    call.end()
  })
}

export function createMetadataTransport(config: RuntimeConfig, inHttpNamespace = false, runtimeDirectory = '/run') {
  const httpHealthStamp = runtimeDirectory + '/http-vpn-health/healthy-since'
  const httpAddress = async () => (inHttpNamespace ? '127.0.0.1' : resolveHttpVpn(config.httpStatus.dnsTimeoutMs))
  const tunnelStatus = config.chromler.vpnRotation.enabled
    ? createTunnelStatus(config.chromler.vpnRotation.controlTimeoutMs)
    : undefined
  return {
    observe: async (role: VpnRole): Promise<MetadataObservation> => {
      const directory = runtimeDirectory + (role === 'browser' ? '/vpn-status' : '/http-vpn-status')
      const evidence = [directory + '/applied.json', directory + '/ip']
      if (inHttpNamespace && role === 'http') evidence.push(httpHealthStamp)
      const files = async () => Promise.all(evidence.map(readMetadataFile))
      const before = await files()
      const applied = parseAppliedVpn(before[0].text)
      if (role === 'browser' && applied.provider !== config.vpns.browser.provider)
        throw new Error('Applied browser VPN provider differs from configuration; apply browser settings')
      const address = role === 'browser' ? '127.0.0.1' : await httpAddress()
      const timeout =
        role === 'browser' ? config.chromler.exitVerification.healthTimeoutMs : config.httpStatus.readTimeoutMs
      let healthy = true
      // A failed authenticated control read is not evidence authorizing tunnel reselection.
      if (role === 'browser' && (await tunnelStatus?.()) === 'stopped') healthy = false
      try {
        await localRead(address, 9999, '/', timeout)
      } catch {
        healthy = false
        if (role === 'http') await rm(httpHealthStamp, { force: true })
      }
      // Unavailable control APIs are not evidence of missing metadata. Only valid empty fields qualify.
      const metadata = healthy
        ? await localRead(
            address,
            8000,
            '/v1/publicip/ip',
            role === 'browser' ? config.chromler.exitVerification.metadataTimeoutMs : timeout,
          )
        : null
      const after = await files()
      if (before.some((file, index) => (index < 2 || healthy) && file.version !== after[index].version))
        throw new Error('VPN changed during local observation')
      const stamp = after[2]
      const currentStamp =
        stamp?.modifiedNs !== undefined &&
        after.slice(0, 2).every((file) => (file.modifiedNs ?? 0n) <= stamp.modifiedNs!)
      const timestamp = currentStamp ? stamp.text.trim() : ''
      // Round up because the Docker probe records whole seconds.
      const healthySince = /^[1-9]\d{0,11}$/.test(timestamp) ? (Number(timestamp) + 1) * 1000 : undefined
      return {
        healthy,
        healthySince,
        countries: applied.countries,
        providerIp: before[1].text.trim(),
        metadata,
        version: JSON.stringify([address, ...before.map((file) => file.version)]),
      }
    },
    request: async (role: VpnRole, service: MetadataService, signal: AbortSignal) => {
      const proxy = role === 'http' ? 'http://' + (await httpAddress()) + ':8888' : undefined
      signal.throwIfAborted()
      return metadataRequest(metadataServices[service], signal, proxy)
    },
  }
}
