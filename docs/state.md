# Persistent state

Keep `COMPOSE_PROJECT_NAME` stable after installation and preserve the `chromler-state`,
`browser-installations`, `browser-control`, `wireguard-config`, `http-wireguard-config`,
`vpn-status` and `http-vpn-status` volumes. One worker owns `chromler.statePath` and its siblings.
The `http-vpn-health` volume holds the transient health observation shared by the HTTP VPN and its
verifiers.

| File                                              | Purpose                                                                | Format version |
| ------------------------------------------------- | ---------------------------------------------------------------------- | -------------- |
| `sites.json`                                      | Site cooldowns and request pacing                                      | 2              |
| `sites.json.vpn-lookup`                           | Metadata-service cooldowns                                             | 2              |
| `sites.json.recovery`                             | Recovery deadlines, tunnel settlement and origin budgets               | 2              |
| `sites.json.vpn-metadata`                         | Metadata pacing and retry deadlines                                    | 1              |
| `applied.json` in each VPN status volume          | Provider identity and country pool                                     | 2              |
| `manifest.json` in `browser-installations`        | Active, previous and staged browser versions and last scheduled window | 1              |
| `last-update.json` in `browser-installations`     | Last browser operation, target version, finish time and error code     | 1              |
| `download-policy.json` in `browser-installations` | Browser download site cooldowns                                        | 2              |

The site, metadata-lookup and browser-download policy files each have a sibling `.mirror` copy.
Preserve both copies. On startup, the coordinator restores a missing copy and keeps the later
deadline for each origin if a write was interrupted. Expired entries are removed on the next save.
The worker also records exhausted origin budgets' stop deadlines in both site policy copies.
This keeps the timed stop in effect if a restore omits `sites.json.recovery`. A longer server
delay extends the stop and preserves the immediate `SITE_VPN_RECOVERY_EXHAUSTED` response.
Keep the recovery file
to preserve rejected exits, cycle counts and tunnel state.
The status endpoint lists up to 100 site entries and reports the total number of cooling sites.

`sites.json.sock` is the private operator socket. Readers require the current format and expected
fields. Unsupported, incomplete or corrupt files stop the affected operation. Preserve saved files
to retain active limits and browser selections.

Back up configuration and state consistently with services stopped. Preserve current state
across restarts, VPN changes and image replacements. Never use `down --volumes`, restore stale
snapshots over newer deadlines or share a state volume between worker replicas. Browser rollback
retains policy state. A release unable to read the current format requires a separately reviewed plan.

When moving a deployment, stop the worker and transfer its configuration and state together.
Preserve active site, metadata and recovery deadlines, including pacing and retry times. If the
destination cannot read the state format, wait for the applicable deadlines before resuming jobs.

The empty Docker volume `chromler-owner-<project>` records which directory owns the deployment.
When moving to another directory on the same Docker daemon, take the old stack down and remove only
that ownership volume. Keep the saved Compose project name. From the physical destination
directory, verify that `.env` selects the original project and no shell override changes it.
Create a stopped setup container for the host CLI to verify. With the worker still stopped,
move only the old directory record aside inside the state volume. Then run validation to
record the new owner with the Go launcher and offline setup service.

```sh
docker compose create vpn-release &&
docker compose run --rm --no-deps -T --entrypoint flock vpn-release \
  -n /app/state flock -n /browser-config sh -ec '
  cd /app/state
  if test -f .deployment-owner.json; then
    backup=$(mktemp .deployment-owner.previous.XXXXXXXX)
    mv .deployment-owner.json "$backup"
  fi
' &&
chromler --dir "$(pwd -P)" validate
```

Keep services stopped until validation succeeds. Leave all policy files,
mirrors, recovery records and credentials in place.
