import { httpVpnCountry } from './http-vpn-status.ts'

export const VPN_PROVIDERS = [
  'airvpn',
  'fastestvpn',
  'ivpn',
  'mullvad',
  'nordvpn',
  'protonvpn',
  'surfshark',
  'windscribe',
] as const
export type VpnProvider = (typeof VPN_PROVIDERS)[number]
export type VpnFilter = 'countries' | 'regions' | 'cities' | 'names' | 'hostnames'
type Capabilities = { regions: boolean; names: boolean; presharedKey: boolean; defaultAddress?: string }
const capabilities: Record<VpnProvider, Capabilities> = {
  airvpn: { regions: true, names: true, presharedKey: true },
  fastestvpn: { regions: false, names: false, presharedKey: false },
  ivpn: { regions: true, names: false, presharedKey: false },
  mullvad: { regions: false, names: false, presharedKey: false },
  nordvpn: { regions: true, names: false, presharedKey: false, defaultAddress: '10.5.0.2/32' },
  protonvpn: { regions: false, names: true, presharedKey: false, defaultAddress: '10.2.0.2/32' },
  surfshark: { regions: true, names: false, presharedKey: false },
  windscribe: { regions: true, names: false, presharedKey: false },
}
export function isVpnProvider(value: unknown): value is VpnProvider {
  return typeof value === 'string' && VPN_PROVIDERS.some((provider) => provider === value)
}
export function providerCapabilities(provider: VpnProvider): Capabilities {
  if (!isVpnProvider(provider)) throw new Error('Unsupported WireGuard provider')
  return capabilities[provider]
}

// Windscribe's pinned catalog stores country groups in Region, not Country.
export function windscribeRegions(countries: readonly string[]): string[] {
  const special: Record<string, string[]> = {
    ca: ['Canada East', 'Canada West', 'WINDFLIX CA'],
    us: ['US Central', 'US East', 'US West', 'WINDFLIX US'],
    gb: ['United Kingdom', 'WINDFLIX UK'],
    jp: ['Japan', 'WINDFLIX JP'],
    ba: ['Bosnia'],
    cz: ['Czech Republic'],
    tr: ['Turkey'],
  }
  return countries.flatMap((name) => {
    const country = httpVpnCountry(name)
    if (!country) throw new Error('Windscribe countries must be recognized country names or codes')
    return special[country.code] ?? [country.name]
  })
}

export function providerFilters(vpn: { provider: VpnProvider } & Record<VpnFilter, string[]>): Record<string, string> {
  const support = providerCapabilities(vpn.provider)
  for (const field of ['regions', 'names'] as const) {
    if (vpn[field].length && !support[field]) throw new Error(field + ' filter is unsupported by ' + vpn.provider)
  }
  let regions = vpn.regions
  if (vpn.provider === 'windscribe') {
    const eligible = windscribeRegions(vpn.countries)
    if (regions.some((region) => !eligible.some((name) => name.toLowerCase() === region.toLowerCase())))
      throw new Error('Windscribe regions must belong to the selected countries')
    if (!regions.length) regions = eligible
  }
  return {
    SERVER_COUNTRIES: vpn.provider === 'windscribe' ? '' : vpn.countries.join(','),
    SERVER_REGIONS: regions.join(','),
    SERVER_CITIES: vpn.cities.join(','),
    SERVER_NAMES: vpn.names.join(','),
    SERVER_HOSTNAMES: vpn.hostnames.join(','),
  }
}
