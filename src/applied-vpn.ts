import { isVpnProvider, type VpnProvider } from './vpn-providers.ts'

export type AppliedVpn = { version: 2; provider: VpnProvider; identity: string; countries: string[] }
export function parseAppliedVpn(text: string): AppliedVpn {
  const value = JSON.parse(text) as Partial<AppliedVpn> | null
  if (
    !value ||
    value.version !== 2 ||
    !isVpnProvider(value.provider) ||
    typeof value.identity !== 'string' ||
    !/^[a-f0-9]{64}$/.test(value.identity) ||
    !Array.isArray(value.countries) ||
    !value.countries.length ||
    value.countries.length > 100 ||
    value.countries.some((country) => typeof country !== 'string' || !country.trim())
  )
    throw new Error('Invalid applied VPN state; refusing an unsafe change')
  return { version: 2, provider: value.provider, identity: value.identity, countries: value.countries }
}
