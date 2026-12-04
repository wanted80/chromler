import { isIP } from 'node:net'
import { providerCapabilities, type VpnProvider } from './vpn-providers.ts'

function parseConfig(input: string): Map<string, string> {
  const values = new Map<string, string>()
  let section = ''
  let peers = 0
  let interfaces = 0
  for (const rawLine of input.split(/\r?\n/)) {
    const line = rawLine.replace(/[#;].*$/, '').trim()
    if (!line) continue
    if (line.startsWith('[')) {
      if (!['[Interface]', '[Peer]'].includes(line)) throw new Error('Unsupported WireGuard section')
      section = line.slice(1, -1)
      if (section === 'Peer') peers += 1
      else interfaces += 1
      continue
    }
    const separator = line.indexOf('=')
    if (!section || separator < 1) throw new Error('Invalid WireGuard configuration line')
    const key = `${section}.${line.slice(0, separator).trim()}`
    if (values.has(key)) throw new Error('Duplicate WireGuard configuration field')
    values.set(key, line.slice(separator + 1).trim())
  }
  if (interfaces !== 1 || peers > 1) throw new Error('One WireGuard interface and at most one peer are required')
  return values
}

function getKey(values: Map<string, string>, name: string, optional = false): string | undefined {
  const value = values.get(name)
  if (optional && !value) return undefined
  if (!value || !/^[A-Za-z0-9+/]{43}=$/.test(value) || Buffer.from(value, 'base64').length !== 32) {
    throw new Error(`Invalid or missing ${name}`)
  }
  return value
}

/** Extract native-provider credentials without resolving or pinning a source endpoint. */
export function prepareWireguardConfig(input: string, provider: VpnProvider): string {
  const support = providerCapabilities(provider)
  const values = parseConfig(input)
  const privateKey = getKey(values, 'Interface.PrivateKey')
  getKey(values, 'Peer.PublicKey', true)
  const presharedKey = getKey(values, 'Peer.PresharedKey', !support.presharedKey)
  const addresses = (values.get('Interface.Address') ?? support.defaultAddress ?? '')
    .split(',')
    .map((address) => address.trim())
  const ipv4Addresses = addresses.filter((address) => {
    const [ip, prefix, extra] = address.split('/')
    return isIP(ip) === 4 && prefix !== undefined && /^\d+$/.test(prefix) && Number(prefix) <= 32 && extra === undefined
  })
  if (!ipv4Addresses.length) throw new Error('An IPv4 WireGuard interface address is required')
  const allowed = values.get('Peer.AllowedIPs')
  if (allowed !== undefined && !allowed.split(',').some((value) => value.trim() === '0.0.0.0/0'))
    throw new Error('The WireGuard peer must route all IPv4 traffic')
  const output = ['[Interface]', `PrivateKey = ${privateKey}`, `Address = ${ipv4Addresses.join(', ')}`]
  const mtu = values.get('Interface.MTU')
  if (mtu) {
    if (!/^\d+$/.test(mtu) || Number(mtu) < 576 || Number(mtu) > 9000) throw new Error('Invalid WireGuard MTU')
    output.push(`MTU = ${mtu}`)
  }
  output.push('', '[Peer]')
  if (presharedKey) output.push(`PresharedKey = ${presharedKey}`)
  output.push('AllowedIPs = 0.0.0.0/0')
  const keepalive = values.get('Peer.PersistentKeepalive')
  if (keepalive) {
    if (!/^\d+$/.test(keepalive) || Number(keepalive) > 65535) throw new Error('Invalid WireGuard keepalive')
    output.push(`PersistentKeepalive = ${keepalive}`)
  }
  return output.join('\n') + '\n'
}
