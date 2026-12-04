# Acceptance coverage

Run fixtures inside Docker with `--network none`. Network responses come from local servers
or injected transports.

| Behavior                                                                              | Evidence                                                                                              |
| ------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------- |
| Eight native providers, credentials, filters, mixed providers and disabled HTTP       | `vpn-providers.test.ts`, `wireguard.test.ts`, `vpn-setup.test.ts`                                     |
| Current state formats, incomplete-state rejection and cooldown persistence            | `vpn-providers.test.ts`, `worker-policy.test.ts`, `vpn-recovery.test.ts`                              |
| VPN metadata verification, shared Retry-After, independent HTTP status and pacing     | `vpn-metadata.test.ts`, `vpn-metadata-transport.test.ts`, `http-vpn-status.test.ts`                   |
| Authenticated tunnel control, recovery coalescing, settlement and restart persistence | `tunnel-control.test.ts`, `vpn-recovery.test.ts`                                                      |
| Accepted request deadlines, retry limits, browser replacement and timeout phases      | `worker.test.ts`, `recovery.integration.test.ts`, `session.integration.test.ts`                       |
| Origins, denial handling, HTML/images and persistent timed cooldowns                  | `request-policy.integration.test.ts`, `image-response.integration.test.ts`, `origin-recovery.test.ts` |
| Browser updates, rollback, private operator socket and maintenance cancellation       | `browser-updates.test.ts`, `operator.test.ts`, `maintenance.integration.test.ts`                      |
| Browser profiles, locale, headers, rendering and headed startup                       | `headed.integration.test.ts`, `session.integration.test.ts`, `automatic-profiles.integration.test.ts` |
| CLI help, version, parsing and local crawl                                            | `chromler.test.ts`, `chromler.integration.test.ts`                                                    |
| Generated schema, examples and documented configuration                               | `runtime-config.test.ts`, `scripts/docs.test.mjs`, `config:check`                                     |
| Compose base and development override validation                                      | `scripts/check-compose.sh`                                                                            |
| Rust install, update, uninstall, ownership checks and preservation of operator data   | `cli/tests/lifecycle.rs` with a temporary deployment and Docker command fixture                       |
| Rust installer rollback and dashboard verification labels                             | Unit tests in `cli/src/install/transaction.rs` and `cli/src/dashboard.rs`                             |
| Loopback dashboard data and bounded diagnostic snapshots                              | `dashboard-data.test.ts`, `diagnostics.test.ts`                                                       |
| Sannysoft and CreepJS report completeness                                             | `sannysoft.test.ts`, `creepjs.test.ts`                                                                |
| Release identity and version consistency                                              | `scripts/release-check.mjs`                                                                           |

Fixtures do not reproduce every provider outage, filesystem power loss or browser crash.
ARM64 requires its own CI run; a configured matrix does not prove execution. No external denial
or browser challenge is provoked for acceptance testing.
