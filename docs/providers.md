# WireGuard providers

Both `vpns.browser.provider` and `vpns.http.provider` are required, even when HTTP is disabled.
The eight supported providers use native WireGuard in the pinned Gluetun image.
The maintainer has tested AirVPN in regular use. For any provider, verify your
exit with `chromler check browser` or `chromler check http` before sending requests.
See the [Gluetun v3.41.4 provider settings](https://github.com/passteque/gluetun/blob/v3.41.4/internal/configuration/settings/provider.go).

| Identifier   | Region filter  | Server-name filter | Preshared key | Address when omitted |
| ------------ | -------------- | ------------------ | ------------- | -------------------- |
| `airvpn`     | Yes            | Yes                | Required      | Required in file     |
| `fastestvpn` | No             | No                 | Optional      | Required in file     |
| `ivpn`       | Yes            | No                 | Optional      | Required in file     |
| `mullvad`    | No             | No                 | Optional      | Required in file     |
| `nordvpn`    | Yes            | No                 | Optional      | `10.5.0.2/32`        |
| `protonvpn`  | No             | Yes                | Optional      | `10.2.0.2/32`        |
| `surfshark`  | Yes            | No                 | Optional      | Required in file     |
| `windscribe` | Country groups | No                 | Optional      | Required in file     |

All providers accept city and hostname filters. Unsupported filter types fail offline validation;
Gluetun validates current catalog values and rejects unavailable pools. The matrix follows the
[pinned catalog](https://github.com/passteque/gluetun/blob/v3.41.4/internal/storage/servers.json) and
[credential requirements](https://github.com/passteque/gluetun/blob/v3.41.4/internal/configuration/settings/wireguard.go).

Windscribe country selections become catalog regions, including Canada East/West, US Central/East/West
and matching WINDFLIX regions. An explicit region list must stay within the selected countries.
Server names such as Proton VPN's `NL#42` are accepted. Browser countries must also have a browser
locale/timezone mapping; the HTTP tunnel is independent of that restriction.

Mount provider-issued WireGuard credentials read-only using `BROWSER_WIREGUARD_CONFIG` and optionally
`HTTP_WIREGUARD_CONFIG`. HTTP may reuse the browser file for the same provider; a disabled HTTP tunnel
needs no second file. Mixed providers need credentials registered with each provider. Never put
keys in JSONC, environment examples, Git or images.

Preparation extracts the private key, optional/required preshared key, IPv4 interface addresses and
supported interface settings. It ignores source endpoints, public peer selection, DNS overrides and
hooks; native Gluetun selects peers from the provider catalog. There is no standalone preparation CLI
or fixed-endpoint/DNS-resolution mode. A private key is always required; a provider access token is
not a WireGuard private key. Optional supplied keys are validated too.

Applied metadata includes provider identity. The same provider and WireGuard identity require disjoint
browser/HTTP country pools, including currently applied and staged settings. Independent providers or
device identities may overlap. Preserve the two-tunnel limit, account limits, authenticated recovery,
request deadlines and cooldowns. Catalog updates use the selected provider through its own VPN.
