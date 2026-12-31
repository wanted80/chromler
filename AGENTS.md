# Chromler project rules

- Run builds, package management, lint, formatting, tests, and chromler diagnostics inside Docker. File inspection and editing may use the app's built-in workspace tools. Do not install packages on the host or change its OS, network, or VPN settings.
- Run tests, crawls, and diagnostics that access external sites through this project's WireGuard/Gluetun service. Confirm the VPN is healthy and verify its exit IP first. Never fall back to a direct connection.
- Tests using only local fixtures may run in Docker with `--network none`. Do not use the host or Docker's default network for external test requests.
- Chromler owns retries and browser VPN recovery. Optional per-request `extraBlockStatuses` selects additional blocked statuses and authorizes response-triggered tunnel reselection for an allowed main-document origin when browser VPN recovery is enabled. Omission or an empty list adds no response-triggered recovery; with recovery disabled, matches end the crawl as `SITE_BLOCKED`. Preserve the original accepted request within its total deadline and attempt limits. Unconfigured denials and browser challenges end the crawl with a structured error. Respect `Retry-After` across retries and exit changes.
- Do not introduce indefinite site pauses or require manual resume. Preserve timed site cooldowns across restarts, reconnections and exit-IP changes.
- Coordinate configured browser VPN recovery through Gluetun's authenticated control API without restarting the worker or VPN container. Preserve the independent HTTP VPN and the two-VPN limit. Never expose the Docker socket to an application container.
- Keep VPN keys and credentials out of Git, logs, and Docker images. Use the ignored `secrets/` directory and runtime mounts; preserve the original provider file.
- Keep changes focused. Use the pinned Go toolchain and verified go.mod and go.sum in Docker. Run the build, vet, formatting checks and relevant tests before handing off changes.
- Preserve unrelated user changes. Do not commit, push, or publish packages/images unless requested.

## Simplicity and optimization

- Prefer straightforward, idiomatic Go. Reuse existing code and standard library features. Introduce a helper or abstraction only when it makes the calling code easier to understand or keeps a shared rule consistent.
- During ports and refactors, remove dead code and redundant work in the affected paths. Consolidate duplicated logic when it represents the same behavior. Keep unrelated cases separate even if they look similar.
- Accept extra complexity for performance only when representative benchmarks or profiles show a meaningful improvement over the simpler implementation. Keep the simpler version when the gain is small or uncertain.
- Preserve observable behavior during cleanup. Verify affected paths with focused tests, including error handling and cancellation where relevant.

## Go skill

- Read and follow the [Go development skill](.agents/skills/golang/SKILL.md) when writing, porting or reviewing Go for the CLI or container services.

## Git

- Commits should be atomic: include only one coherent change or fix, and do not mix unrelated work.
- Commit messages should be succinct and describe the change being made.
- Use Conventional Commits: `<type>(<optional scope>): <description>`.

## Authorized crawling and safety

These project limits supplement OpenAI's policies; they do not override them or guarantee that no warnings will occur.

- Keep work limited to lawful, authorized crawling and project maintenance. Establish approved target origins, permitted data/actions, and request limits from existing task/project context before live access. Public reachability or a configured allowlist alone does not establish permission. If scope is unclear, continue with local fixtures and clarify before contacting the target.
- Respect robots.txt, published automation policies, access terms, and rate limits. Prefer official APIs, licensed feeds, or permitted exports when available.
- Do not solve or bypass CAPTCHAs or browser challenges. Keep browser-profile validation on local fixtures or explicitly permitted test environments. Response-triggered VPN recovery requires an explicit per-request `extraBlockStatuses` match on an allowed main-document origin and must preserve all cooldowns, request limits and deadlines.
- Use the configured VPN for transport privacy and isolation. Apply denial handling and request limits to every entry point, including the worker, container CLI, shared crawl code, HTTP proxy clients, and diagnostics. Changing exits or clients, restarting services, or deleting saved state must not shorten a required cooldown. Honor Retry-After without imposing a permanent manual lock on later crawl jobs. Internal operator commands use the worker coordinator.
- Keep security checks scoped to project code and isolated local fixtures. Do not scan or exploit third-party systems, attempt credential attacks, or run disruptive load tests. Test denials, challenges, and recovery with local fixtures instead of provoking protections on live sites.
- Collect only data required for the authorized task. Do not access private or account-only data without explicit authorization, and keep credentials, tokens, session cookies, and sensitive personal data out of fixtures and diagnostic output.
- If an OpenAI safety warning or policy refusal occurs, stop the affected activity and report the context. Do not disguise intent, split requests, switch tools/models/accounts, or weaken safeguards to evade enforcement. Continue permitted local work and use OpenAI's review/support process for suspected mistakes.
