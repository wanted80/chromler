import assert from 'node:assert/strict'
import { test } from 'node:test'
import { prepareWireguardConfig } from '../wireguard.ts'
import { VPN_PROVIDERS } from '../vpn-providers.ts'

// Deterministic throwaway fixture material, never account credentials.
const KEY = Buffer.alloc(32, 1).toString('base64')
const CONFIG = `[Interface]
PrivateKey = ${KEY}
Address = 10.1.2.3/32, fd00::1/128
DNS = 10.128.0.1
MTU = 1320
PostUp = never execute configuration commands
[Peer]
PublicKey = ${KEY}
PresharedKey = ${KEY}
Endpoint = unresolvable.invalid:1637
AllowedIPs = 0.0.0.0/0,::/0
PersistentKeepalive = 25
`
await test('native provider preparation keeps IPv4 credentials without endpoints, DNS or executable hooks', () => {
  for (const provider of VPN_PROVIDERS) {
    const output = prepareWireguardConfig(CONFIG, provider)
    assert.match(output, /Address = 10\.1\.2\.3\/32\n/)
    assert.match(output, /AllowedIPs = 0\.0\.0\.0\/0\n/)
    assert.match(output, /MTU = 1320/)
    assert.match(output, /PersistentKeepalive = 25/)
    assert.ok(output.includes(`PrivateKey = ${KEY}`))
    assert.ok(output.includes(`PresharedKey = ${KEY}`))
    assert.doesNotMatch(output, /Endpoint|PublicKey|fd00|::\/0|DNS|PostUp|never execute/)
  }
})
await test('only AirVPN requires a preshared key and supplied optional keys remain validated', () => {
  const noPsk = CONFIG.replace(`PresharedKey = ${KEY}`, '')
  for (const provider of VPN_PROVIDERS) {
    if (provider === 'airvpn') assert.throws(() => prepareWireguardConfig(noPsk, provider), /PresharedKey/)
    else assert.doesNotMatch(prepareWireguardConfig(noPsk, provider), /PresharedKey/)
    assert.throws(() =>
      prepareWireguardConfig(CONFIG.replace(`PresharedKey = ${KEY}`, 'PresharedKey = invalid'), provider),
    )
  }
})
await test('minimal NordVPN and Proton VPN credentials use their provider address defaults', () => {
  const minimal = `[Interface]\nPrivateKey = ${KEY}\n`
  assert.match(prepareWireguardConfig(minimal, 'nordvpn'), /Address = 10\.5\.0\.2\/32/)
  assert.match(prepareWireguardConfig(minimal, 'protonvpn'), /Address = 10\.2\.0\.2\/32/)
  assert.throws(() => prepareWireguardConfig(minimal, 'mullvad'), /address/)
  assert.match(prepareWireguardConfig(minimal + 'Address = 10.8.0.2/32\n', 'mullvad'), /Address = 10\.8\.0\.2\/32/)
})
await test('malformed credentials, unsupported sections and split tunnels fail without leaking values', () => {
  for (const input of [
    CONFIG.replace('0.0.0.0/0', '10.0.0.0/8'),
    CONFIG.replace('10.1.2.3/32, ', ''),
    CONFIG.replace(`PrivateKey = ${KEY}`, 'PrivateKey = do-not-log-this-secret'),
    CONFIG.replace('MTU = 1320', 'MTU = 1'),
    CONFIG.replace('PersistentKeepalive = 25', 'PersistentKeepalive = -1'),
    CONFIG + '\n[Peer]\n',
    CONFIG + '\n[Interface]\n',
    CONFIG + '\n[Unknown]\n',
    CONFIG.replace(`PrivateKey = ${KEY}`, `PrivateKey = ${KEY}\nPrivateKey = ${KEY}`),
  ])
    assert.throws(
      () => prepareWireguardConfig(input, 'airvpn'),
      (error: unknown) => {
        assert.ok(error instanceof Error)
        assert.doesNotMatch(error.message, /do-not-log-this-secret/)
        assert.ok(!error.message.includes(KEY))
        return true
      },
    )
})
