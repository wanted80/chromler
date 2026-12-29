import { VPN_PROVIDERS } from './vpn-providers.ts'
import {
  requestDefaults,
  browserTimingDefaults,
  verificationDefaults,
  vpnMetadataDefaults,
  recoveryDefaults,
  updateDefaults,
  httpTimingDefaults,
  diagnosticDefaults,
  httpStatusDefaults,
  setupDefaults,
} from './operational-settings.ts'

import { BROWSER_PROFILE_COUNTRIES } from './browser-profiles/countries.ts'

export type Schema = {
  type: 'object' | 'array' | 'string' | 'integer' | 'boolean'
  description: string
  default?: unknown
  enum?: (string | number | boolean)[]
  properties?: Record<string, Schema>
  required?: string[]
  additionalProperties?: false
  items?: Schema
  minItems?: number
  maxItems?: number
  uniqueItems?: boolean
  minLength?: number
  maxLength?: number
  pattern?: string
  minimum?: number
  maximum?: number
  format?: string
}

const object = (description: string, properties: Record<string, Schema>, required: string[] = []): Schema => ({
  type: 'object',
  description,
  properties,
  required,
  additionalProperties: false,
})
const integer = (description: string, value: number, minimum: number, maximum: number): Schema => ({
  type: 'integer',
  description,
  default: value,
  minimum,
  maximum,
})
const string = (description: string, value?: string, format?: string): Schema => ({
  type: 'string',
  description,
  ...(value === undefined ? {} : { default: value }),
  minLength: 1,
  maxLength: 256,
  ...(format ? { format } : {}),
})
const list = (description: string, items: Schema, value: unknown[] = [], minItems = 0, maxItems = 100): Schema => ({
  type: 'array',
  description,
  items,
  default: value,
  minItems,
  maxItems,
  uniqueItems: true,
})
const describeIntegers = <Key extends string>(
  defaults: Record<Key, number>,
  descriptions: Record<NoInfer<Key>, string | Schema>,
): Record<Key, Schema> =>
  Object.fromEntries(
    (Object.keys(defaults) as Key[]).map((key) => {
      const description = descriptions[key]
      const milliseconds = key.endsWith('Ms')
      return [
        key,
        typeof description === 'string'
          ? integer(
              description + ' Default is ' + String(defaults[key]) + (milliseconds ? ' ms.' : '.'),
              defaults[key],
              1,
              milliseconds ? 2147483647 : 1000,
            )
          : description,
      ]
    }),
  ) as Record<Key, Schema>

const { enabled: recoveryEnabled, ...recoveryIntegers } = recoveryDefaults
const {
  enabled: updatesEnabled,
  automatic: updatesAutomatic,
  weekday: updateWeekday,
  time: updateTime,
  timezone: updateTimezone,
  ...updateIntegers
} = updateDefaults

const filter = (description: string, value: string[] = [], minItems = 0) =>
  list(
    description,
    { ...string('A catalog filter value.'), pattern: '^[A-Za-z0-9][A-Za-z0-9 ._#-]*$' },
    value,
    minItems,
  )
const ips = (description: string) => list(description, string('IPv4 address.', undefined, 'ipv4'))
const vpn = (country: string, role: string): Schema =>
  object(
    role +
      ' VPN settings. Required object with explicit provider and countries; other omitted settings use child defaults. Regenerate this VPN setup and recreate its VPN after edits. Browser VPN replacement also requires worker reattachment.',
    {
      provider: {
        type: 'string',
        enum: [...VPN_PROVIDERS],
        default: 'airvpn',
        description:
          'Native WireGuard provider; required lowercase identifier even when this tunnel is disabled. Choose airvpn, fastestvpn, ivpn, mullvad, nordvpn, protonvpn, surfshark or windscribe. No default is assumed on omission. Credentials must match this provider; regenerate and recreate the VPN after edits.',
      },
      countries: filter(
        'Eligible provider countries; required array of 1–100 unique catalog names, default/example ["' +
          country +
          '"]. Omission and empty are invalid. Country matching is case insensitive. Shared WireGuard identities require explicit disjoint countries, including the other VPN’s currently applied and staged pools. Separate device identities may overlap. Additional filters intersect these countries; an empty eligible pool fails closed. Regenerate and recreate this VPN.' +
          (role === 'Browser'
            ? ' Browser countries require profile mappings: ' +
              BROWSER_PROFILE_COUNTRIES.map((item) => item.name).join(', ') +
              '. Known aliases and country codes are normalized to catalog names; duplicate aliases are rejected. HTTP countries remain independent.'
            : ''),
        [country],
        1,
      ),
      regions: filter(
        'Optional catalog region filter (AirVPN, IVPN, NordVPN, Surfshark and Windscribe only); array of 0–100 names, default []. Empty or omission adds no region restriction. Values must remain within selected countries; filters intersect, reducing recovery choices. Regenerate and recreate this VPN.',
      ),
      cities: filter(
        'Optional catalog city filter; array of 0–100 names, default []. Empty or omission adds no city restriction. Cities outside the selected countries leave no eligible server. Narrow pools reduce availability. Regenerate and recreate this VPN.',
      ),
      names: filter(
        'Optional catalog server names (AirVPN and Proton VPN only); array of 0–100 names, default []. Empty or omission permits all servers matching the other filters. A single name prevents recovery to another server; country constraints still apply. Regenerate and recreate this VPN.',
      ),
      hostnames: filter(
        'Optional catalog server hostnames; array of 0–100 names, default []. Empty or omission adds no hostname restriction. This is the narrowest filter; removed hosts can make the pool unavailable after an update. Countries still apply. Regenerate and recreate this VPN.',
      ),
      recovery: object(
        'Native Gluetun tunnel recovery. Object; omission uses child defaults. Request-configured browser status recovery uses the authenticated control API; other site denials do not trigger tunnel changes. Regenerate and recreate this VPN after changes.',
        {
          automatic: {
            type: 'boolean',
            enum: [true],
            default: true,
            description:
              'Keep failed-tunnel recovery enabled; boolean, default and only accepted value true. False is rejected. Gluetun reconnects only this VPN within its eligible pool; no transfer to the other VPN or direct fallback. Site cooldowns survive recovery. Regenerate and recreate this VPN.',
          },
        },
      ),
      serverUpdates: object(
        'Provider catalog refresh policy. Object; omission uses child defaults. Refreshes use this VPN and do not intentionally rotate a healthy connection. Regenerate and recreate this VPN.',
        {
          intervalHours: integer(
            'Catalog refresh interval; integer hours, default 24, range 1–168. Zero is rejected to preserve automatic updates. Shorter intervals add provider/DNS traffic. Filters remain in force after updates; unavailable pools fail closed. Regenerate and recreate this VPN.',
            24,
            1,
            168,
          ),
          minRatio: {
            type: 'integer',
            minimum: 1,
            maximum: 100,
            default: 80,
            description:
              'Minimum catalog size retained by an update; integer percent, default 80, range 1–100. Zero is invalid. Gluetun rejects unexpectedly small catalogs; higher values can reject legitimate removals. Regenerate and recreate this VPN.',
          },
        },
      ),
    },
    ['provider', 'countries'],
  )

export const configurationSchema: Schema & { $schema: string; $id: string } = {
  $schema: 'http://json-schema.org/draft-07/schema#',
  $id: 'https://github.com/wanted80/chromler/blob/main/config.schema.json',
  ...object(
    'Chromler service configuration. JSONC comments and trailing commas are accepted. Unknown and duplicate properties are errors. No service runtime environment overrides exist.',
    {
      version: {
        type: 'integer',
        enum: [1],
        default: 1,
        description:
          'Configuration format version; required integer, only 1 is accepted. No omission or automatic migration. Validate the whole file before applying any service group.',
      },
      setup: object(
        'Timeouts for offline VPN setup and the host CLI readiness wait. These settings take effect the next time a command runs setup or waits for services.',
        describeIntegers(setupDefaults, {
          lockTimeoutMs:
            'How long offline VPN setup waits for the shared lock before failing. The lock prevents browser and HTTP VPN setup from writing configuration concurrently.',
          lockPollIntervalMs:
            'How often offline VPN setup checks whether the shared lock is available. Must be at most lockTimeoutMs.',
          serviceWaitTimeoutMs:
            'How long the host CLI waits for service readiness or VPN verification during lifecycle commands. The CLI rounds up to whole seconds.',
        }),
      ),
      httpStatus: object(
        'Timeouts for the worker’s HTTP VPN status listener and its local requests to the independent HTTP VPN. Recreate the worker after edits.',
        describeIntegers(httpStatusDefaults, {
          dnsTimeoutMs:
            'Time allowed to resolve the http-vpn Compose service through Docker DNS. Used before local VPN status checks and before external metadata requests through its proxy.',
          readTimeoutMs:
            'Time allowed for each local health or metadata response from the HTTP VPN, including the response body.',
          headersTimeoutMs:
            'Time allowed for a client to send complete request headers to the HTTP VPN status listener. Must be at most requestTimeoutMs.',
          requestTimeoutMs:
            'Time allowed for the HTTP VPN status listener to receive an entire client request. The worker’s local VPN reads use readTimeoutMs.',
          keepAliveTimeoutMs:
            'Idle time the HTTP VPN status listener allows on a reusable connection after sending a response.',
        }),
      ),
      vpns: object(
        'Independent provider WireGuard pools. Required object. Credentials belong only in read-only secret mounts selected by .env, never here. Sharing an account differs from sharing a WireGuard identity. Both generated/status volumes must remain separate.',
        {
          browser: object(
            'Browser VPN and worker settings. Provide a provider and countries even when disabled. Apply the browser group after edits.',
            {
              enabled: {
                type: 'boolean',
                default: true,
                description:
                  'Start the browser VPN and worker together. Default true. Set false and enable the HTTP VPN for a standalone HTTP proxy without Chromium.',
              },
              ...vpn('Netherlands', 'Browser').properties,
            },
            ['provider', 'countries'],
          ),
          http: object(
            'Optional HTTP transport VPN. Required configuration object with explicit provider and countries; other omitted settings use child defaults. Enabling it also requires Compose profile http. Changes affect HTTP setup/VPN only unless changing shared country pools.',
            {
              enabled: {
                type: 'boolean',
                default: false,
                description:
                  'Enable HTTP VPN configuration generation, the worker-hosted HTTP status endpoint and terminal status; boolean, default false. Apply the HTTP group to start or stop the HTTP VPN. Compose uses the http profile. The worker reads the applied HTTP country pool on each status request.',
              },
              ...vpn('Sweden', 'HTTP').properties,
            },
            ['provider', 'countries'],
          ),
        },
        ['browser', 'http'],
      ),
      chromler: object(
        'Persistent browser worker settings. Required object. Apply chromler-only edits by recreating worker. Safeguards: serial execution, bounded internal retries, headless by default, no request-specific proxy, VPN health checks before jobs, IPv4 kill switch and VPN DNS. POST /crawl requires url (≤8192 characters) and allowedOrigins (1–100 unique public HTTPS origins, including the target and permitted redirects). Optional extraBlockStatuses contains 0–100 unique integer statuses 400–599, excluding fixed 403/429; omission or [] adds no extra blocked statuses or response-triggered rotation. With chromler.vpnRotation.enabled, matches request shared tunnel recovery and bounded retry of the original URL; otherwise matches return SITE_BLOCKED. Matches apply only to allowed main-document origins. Fixed 403/challenge errors, 429 cooldowns and Retry-After remain mandatory. Cooldowns cover original and responding redirect origins and survive restarts and changes to request lists. Request permissions remain per request; rotation statuses do not authorize target access. expectedSelector (nonempty CSS ≤1024 characters; images cannot satisfy it) and timeoutMs (integer from 1000 to maxRequestTimeoutMs, defaults to navigationTimeoutMs) are optional. Optional responseType "json" captures the original UTF-8 JSON text and conflicts with expectedSelector. Request bodies ≤16 KiB. HTML, JSON and decompressed images ≤5 MiB. Cancellation closes the active page. Main image/* responses, including SVG, return image bytes. The JSON envelope encodes images as base64 with encoding and contentType. HTML response contracts remain unchanged.',
        {
          ...describeIntegers(requestDefaults, {
            crawlDeadlineMs:
              'Total time for an accepted crawl, including queueing, browser startup, site cooldowns, recovery and retries. Must cover maxRequestTimeoutMs plus processingAllowanceMs.',
            processingAllowanceMs:
              'Extra time per crawl attempt for rendering and reading content beyond its navigation timeout. The remaining crawlDeadlineMs caps the attempt.',
            maxNavigationAttempts:
              'Maximum crawl attempts per accepted job, including the initial attempt and any retry. A failed replacement browser launch can consume an attempt.',
            schedulerIntervalMs:
              'How often the worker checks queued jobs for expiration and starts the next eligible job.',
            queueFullRetryMs:
              'Delay advertised in Retry-After when the worker rejects a request because its queue is full.',
            rateLimitCooldownMs:
              'Minimum cooldown after HTTP 429. The worker honors a longer Retry-After and persists the resulting cooldown.',
            challengeCooldownMs:
              'Minimum site cooldown after a browser challenge. The worker ends the challenged crawl and saves the longest applicable delay, including Retry-After and the HTTP 429 minimum.',
            navigationTimeoutMs: integer(
              'Default navigation timeout; integer milliseconds, default 45000, minimum 1000. Must not exceed maxRequestTimeoutMs. Each attempt is bounded by the remaining accepted crawl deadline. Restart worker.',
              requestDefaults.navigationTimeoutMs,
              1000,
              2147483647,
            ),
            maxRequestTimeoutMs: integer(
              'Maximum request timeoutMs; integer milliseconds, default 60000, minimum 1000. The total crawl deadline must cover this plus processingAllowanceMs. Restart worker.',
              requestDefaults.maxRequestTimeoutMs,
              1000,
              2147483647,
            ),
          }),
          http: object(
            'Timeouts for the crawl API, private operator socket and worker shutdown. Recreate the worker after edits.',
            describeIntegers(httpTimingDefaults, {
              requestTimeoutMs:
                'Time allowed for the crawl API to receive an entire HTTP request. After acceptance, the crawl uses crawlDeadlineMs.',
              headersTimeoutMs:
                'Time allowed to receive complete HTTP headers. Must be at most requestTimeoutMs. The private operator socket caps this at controlTimeoutMs.',
              keepAliveTimeoutMs:
                'Idle time allowed on a reusable HTTP connection after the crawl API or private operator socket sends a response.',
              controlTimeoutMs:
                'Time limit for a command through the private operator socket. Caps the optional wait for VPN verification.',
              shutdownTimeoutMs:
                'Grace period for the worker to close listeners and clean up after a termination signal before forcing exit.',
            }),
          ),
          vpnRotation: object(
            'Optional shared browser tunnel recovery. Disabled until enabled. Each request supplies optional extraBlockStatuses; omission or [] never rotates in response to a website. Site state survives recovery.',
            {
              enabled: {
                type: 'boolean',
                default: recoveryEnabled,
                description:
                  'Enable chromler-owned tunnel recovery, default false. Use authenticated loopback control; restart worker.',
              },
              ...describeIntegers(recoveryIntegers, {
                cycleTimeoutMs:
                  'Total time for one shared browser VPN recovery cycle. Must cover tunnelSettleMs, reconnectTimeoutMs and two controlTimeoutMs intervals.',
                maxReselections:
                  'Maximum tunnel reselections in one shared recovery cycle. The remaining cycle time can limit how many fit, and the count survives worker restarts.',
                reconnectTimeoutMs:
                  'Time allowed to confirm tunnel health and independently verify the browser VPN exit after reconnection. Must fit within cycleTimeoutMs.',
                pollIntervalMs:
                  'Time between tunnel status, health or pending verification checks during recovery. Must be at most reconnectTimeoutMs.',
                reselectionDelayMs:
                  'Wait before another reselection in the same recovery cycle when the previous reconnection was unusable.',
                backoffMs:
                  'Wait after a recovery failure before the worker can resume recovery. The retry deadline survives worker restarts.',
                cooldownMs:
                  'Minimum site cooldown after a main-document response triggers configured recovery. A longer Retry-After takes precedence.',
                rejectedExitRetentionMs:
                  'How long the worker remembers a browser exit IP rejected by an origin. While the record is valid, crawls to that origin cannot use that IP.',
                controlTimeoutMs:
                  'Time allowed for one authenticated Gluetun control request to read, stop or start the browser VPN tunnel.',
                maxOriginRecoveryCycles: integer(
                  'Maximum shared recovery cycles per exact origin without a successful crawl, default 3. Individual tunnel reselections do not count as separate cycles. Persisted across URLs and restarts; exhaustion returns SITE_VPN_RECOVERY_EXHAUSTED and stops that origin temporarily.',
                  recoveryDefaults.maxOriginRecoveryCycles,
                  1,
                  1000,
                ),
                tunnelSettleMs: integer(
                  'Quiet interval after confirmed browser tunnel shutdown before starting another connection; integer milliseconds, default 240000 (four minutes), minimum 1. Conservative margin, not a guaranteed provider account-slot release time. The absolute deadline and reserved duration survive worker restarts, backoff and shorter configuration edits. Unexpected tunnel starts reset the interval. Restart worker; the recovery cycle must cover settlement, reconnection and two control requests.',
                  recoveryDefaults.tunnelSettleMs,
                  1,
                  2147483647,
                ),
                originFailureCooldownMs: integer(
                  'Timed origin stop after recovery exhaustion in milliseconds, default 86400000 (24 hours). Absolute deadlines survive restarts and configuration edits; longer upstream Retry-After still applies. The budget renews after this stop expires, without manual resume.',
                  recoveryDefaults.originFailureCooldownMs,
                  1,
                  2147483647,
                ),
              }),
            },
          ),
          browserUpdates: object(
            'Persistent Chrome for Testing Stable updates. Downloads and activation are separate. All commands use the worker local control socket; restart worker after configuration edits.',
            {
              enabled: {
                type: 'boolean',
                default: updatesEnabled,
                description:
                  'Enable coordinated browser downloads, activation and rollback. Boolean, default true. Set false to turn off browser updates and their scheduler. Restart worker after edits.',
              },
              automatic: {
                type: 'boolean',
                default: updatesAutomatic,
                description:
                  'Enable scheduled updates. Boolean, default true. Scheduling requires browser updates to be enabled. Set false to keep manual updates only. Busy or missed windows are skipped. Restart worker after edits.',
              },
              ...describeIntegers(updateIntegers, {
                windowMs:
                  'Length of the browser activation window from the configured weekday and local start time. The window must end by local midnight.',
                interruptionMs:
                  'Total maintenance budget for draining work, checking and activating a browser, and reserving rollback time. Must cover drainTimeoutMs, compatibilityTimeoutMs and rollbackTimeoutMs.',
                downloadTimeoutMs:
                  'Time budget for verifying the VPN, retrieving the Chrome for Testing manifest and downloading a candidate for staging.',
                drainTimeoutMs:
                  'Time allowed for an active crawl to finish before browser maintenance proceeds. If the drain times out, queued jobs resume with the current browser.',
                compatibilityTimeoutMs:
                  'Time allowed for a candidate browser to pass local compatibility checks before activation.',
                rollbackTimeoutMs:
                  'Time reserved to restore the previous browser if activation fails, including when activation was cancelled.',
                pollIntervalMs:
                  'How often the automatic updater checks whether the activation window is open and the worker is idle.',
              }),
              weekday: integer(
                'ISO activation weekday, Monday=1 through Friday=5; integer, default Thursday=4. Weekends are excluded. Busy or missed automatic windows are skipped; restart worker after schedule edits.',
                updateWeekday,
                1,
                5,
              ),
              time: {
                ...string(
                  'Local activation window start in HH:mm; string, default 07:00 in the configured timezone. The window must finish before midnight. Restart worker after schedule edits.',
                  updateTime,
                ),
                pattern: '^([01][0-9]|2[0-3]):[0-5][0-9]$',
              },
              timezone: string(
                'IANA activation schedule timezone; string, default Europe/Rome. Daylight saving is handled in local time and persisted window dates prevent duplicate activation. Restart worker after schedule edits.',
                updateTimezone,
                'timezone',
              ),
            },
          ),
          browser: object(
            'Browser lifecycle and rendering. Object; omission uses child defaults. Contexts retain cookies only in memory per origin; no cookies enter diagnostics. Restart worker after edits.',
            {
              ...describeIntegers(browserTimingDefaults, {
                launchTimeoutMs: 'Time allowed to launch Chromium and, in headed mode, start its private X display.',
                protocolTimeoutMs:
                  'Time allowed for a single Chromium DevTools protocol call. Navigation, page reads and crawl deadlines can impose shorter limits.',
                closeTimeoutMs: 'Grace period for closing a page or Chromium before terminating the browser process.',
                windowTimeoutMs:
                  'Time allowed for Chromium to report usable window dimensions while applying the browser profile.',
                networkIdleTimeMs:
                  'How long network activity must stay idle for the optional page-settling check to succeed. networkIdleTimeoutMs caps the overall wait.',
                retryDelayMs:
                  'Base delay before retrying a transient crawl failure. Site pacing and Retry-After can postpone the next attempt. Must be at most maxRetryDelayMs.',
                maxRetryDelayMs:
                  'Largest upstream Retry-After for which a transient HTTP error (500, 502, 503, 504 or 522) may be retried in the same crawl. A longer delay still applies to future jobs.',
                documentTimeoutMs: integer(
                  'Maximum time for each HTML read and the optional document-complete wait; integer milliseconds, default 10000. A stalled HTML read fails the attempt so the worker can retry within its existing limits. The document-complete wait remains optional. Bounded by the remaining crawl deadline. Restart worker after edits.',
                  browserTimingDefaults.documentTimeoutMs,
                  1,
                  2147483647,
                ),
              }),
              headless: {
                type: 'boolean',
                default: true,
                description:
                  'Run Chrome headless; boolean, default true. False starts real headed Chrome on a private Xvfb display inside the container. Native profiles report the actual browser environment; headed mode does not guarantee diagnostic acceptance. Restart worker after edits.',
              },
              softwareRendering: {
                type: 'boolean',
                default: false,
                description:
                  'Explicitly select ANGLE/SwiftShader CPU rendering; boolean, default false. Useful for headed compatibility checks in GPU-less containers, with additional CPU usage and weaker GPU-process isolation. Native mode reports the actual software renderer. Enable only for trusted permitted content; restart worker after edits.',
              },
              os: {
                ...string(
                  'Automatic browser profile; string, default windows. Accepts windows, macos or native. Native uses the actual runtime OS and GPU instead of a copied hardware identity. The verified browser VPN country selects locale, navigator languages, Accept-Language and timezone from 16 European mappings, with stable IDs such as windows-nl, macos-nl and native-nl. Country changes replace Chrome between jobs and retain site cooldowns. Missing or inconsistent VPN metadata returns recoverable HTTP 503 VPN_UNAVAILABLE before target access. Apply browser VPN configuration before starting the worker; profile-only edits require worker recreation.',
                  'windows',
                ),
                enum: ['windows', 'macos', 'native'],
              },
              executablePath: {
                ...string(
                  'Chromium executable absolute path inside the image; string, default /usr/bin/chromium. Keep this path and its symlink target outside /app/browsers/installations and /app/browsers/staging. The service passes this explicitly and does not use PUPPETEER_EXECUTABLE_PATH overrides. Changing binaries may affect fingerprint compatibility; mount/build the binary first, then restart worker.',
                  '/usr/bin/chromium',
                ),
                pattern: '^/[A-Za-z0-9/_.-]+$',
              },
              blockedResourceTypes: list(
                'Resource types aborted before download; array, default ["image","media"] blocks embedded page assets. Direct image documents submitted as the job URL still download. Empty permits all resources and can increase bandwidth/memory. Accepted values are the Chromium resource types in the schema. Blocking document/script/styles/fonts can break content or change rendering. Restart worker.',
                {
                  ...string('Chromium resource type.'),
                  enum: [
                    'document',
                    'stylesheet',
                    'image',
                    'media',
                    'font',
                    'script',
                    'texttrack',
                    'xhr',
                    'fetch',
                    'prefetch',
                    'eventsource',
                    'websocket',
                    'manifest',
                    'signedexchange',
                    'ping',
                    'cspviolationreport',
                    'preflight',
                    'other',
                  ],
                },
                ['image', 'media'],
                0,
                19,
              ),
              networkIdleTimeoutMs: integer(
                'Maximum optional network-idle wait after document settlement; integer milliseconds, default 5000, range 1–30000. Zero is invalid. Idle time is configurable via networkIdleTimeMs; timeout is tolerated. Larger values increase latency, still subject to the total crawl deadline. documentTimeoutMs controls the optional document-complete wait. Restart worker.',
                5000,
                1,
                30000,
              ),
              maxContexts: integer(
                'Maximum retained origin contexts per browser; integer count, default 8, range 1–32. Zero is invalid. The oldest context is closed at capacity; smaller limits discard sessions sooner and reduce memory. Browser recycling clears all contexts. Restart worker.',
                8,
                1,
                32,
              ),
            },
          ),
          minIntervalMs: integer(
            'Minimum delay after a job before another job for the same origin; integer milliseconds, default 2000, range 0–3600000. Zero disables pacing only, never cooldowns. Pacing waits count against the total crawl deadline; higher values reduce throughput. Restart worker.',
            2000,
            0,
            3600000,
          ),
          maxQueue: integer(
            'Waiting job capacity, excluding the active job; integer count, default 20, range 1–100. Zero is invalid. Full queues return QUEUE_FULL without target requests; more waiting jobs consume client connections. Restart worker.',
            20,
            1,
            100,
          ),
          queueTimeoutMs: integer(
            'Maximum ordinary queue wait; recovery, maintenance and site cooldown waits are excluded but count toward crawlDeadlineMs; integer milliseconds, default 60000, range 1000–300000. Zero is invalid. Expired jobs never navigate; client deadlines need this delay plus crawl time. Restart worker.',
            60000,
            1000,
            300000,
          ),
          maxJobsPerBrowser: integer(
            'Recycle Chromium after this many attempted navigations; integer count, default 100, range 1–10000. Zero is invalid. Recycling happens between jobs, also after disconnection; it clears in-memory browser sessions but preserves site cooldowns. Lower counts add launch latency. Restart worker.',
            100,
            1,
            10000,
          ),
          statePath: {
            ...string(
              'Persistent site cooldown and pacing JSON file; absolute path under /app/state, default /app/state/sites.json. Omission uses default; empty is invalid and cannot disable persistence. Shared exit lookup cooldowns use a sibling file with the .vpn-lookup suffix; metadata pacing and retry deadlines use .vpn-metadata. Recovery uses a sibling .recovery file and the owner-only command socket uses .sock. Keep all state files and their named volume across upgrades; one worker owns them. Only the current complete state format is accepted; no state conversion is performed. Unreadable/corrupt state or failed writes stop work. Moving the path requires preserving all state files. Restart worker.',
              '/app/state/sites.json',
            ),
            pattern: '^/app/state/[A-Za-z0-9_-]+\\.json$',
          },
          exitVerification: object(
            'Independent browser exit validation. Object; omission uses child defaults. Fixed local health endpoint 127.0.0.1:9999 and provider file /run/vpn-status/ip; external lookup is https://api.ipify.org through the browser VPN. Cached country metadata is read from loopback GET http://127.0.0.1:8000/v1/publicip/ip, must match the verified IP and browser country pool, and is checked before each job. Dashboard reads cached evidence only and never calls this check.',
            {
              ...describeIntegers(verificationDefaults, {
                healthTimeoutMs:
                  'Time allowed for the worker to read Gluetun’s local browser VPN health endpoint, including during tunnel recovery.',
                lookupTimeoutMs:
                  'Time allowed for one independent browser exit IP lookup. If vpnMetadata.requestTimeoutMs is shorter, it takes precedence.',
                metadataTimeoutMs:
                  'Time allowed to read the browser VPN’s cached public IP and country from Gluetun’s local control API.',
                deniedCooldownMs:
                  'Minimum shared cooldown when a metadata service refuses access, rate-limits a request or sends a challenge header. A longer Retry-After takes precedence.',
                statusIntervalMs:
                  'Minimum interval between background worker readiness checks. Accepted jobs still check VPN health before access.',
              }),
              expectedIps: ips(
                'Optional extra IPv4 exit restriction; array of 0–100 IPs, default []. Empty allows any independently verified exit matching Gluetun’s reported address. A nonempty list must include every possible eligible exit after reselection/updates or jobs fail closed. It does not steer VPN selection. Restart worker.',
              ),
              forbiddenIps: ips(
                'IPv4 exits to reject, usually the host’s ordinary public addresses; array of 0–100 IPs, default []. Empty adds no restriction. Must not overlap expectedIps. VPN verification and kill switch still apply. Restart worker.',
              ),
              cacheMs: integer(
                'Cache lifetime for successful independent exit checks; integer milliseconds, default 60000, range 0–300000. Zero checks on every guarded request and adds external traffic/latency. Local health is always checked, and a changed provider IP invalidates the cache immediately. Failed revalidation cannot extend the successful cache lifetime. Denials/challenges impose the configured deniedCooldownMs persisted cooldown, default 60000 milliseconds; longer Retry-After delays are preserved across worker restarts and exit changes, and expire automatically. Restart worker.',
                60000,
                0,
                300000,
              ),
            },
          ),
          vpnMetadata: object(
            'Automatic metadata recovery for both VPNs. Local health is sampled without external requests. Missing native metadata is recovered through ipify and ifconfig.co only after sustained health. Recovered exits expire and are reverified; no tunnel restart or provider-file write occurs. Shared pacing, Retry-After and retry deadlines persist in .vpn-lookup and .vpn-metadata siblings of statePath. Restart worker after edits.',
            {
              ...describeIntegers(vpnMetadataDefaults, {
                healthIntervalMs:
                  'How often the metadata coordinator samples local VPN health and checks for missing metadata. Must be at most maxAgeMs.',
                recoveryDelayMs:
                  'How long a tunnel must stay healthy before the worker falls back to external lookups for missing Gluetun metadata.',
                revalidateMs:
                  'Interval before rechecking a recovered exit. Must be at most maxAgeMs. Persisted retry deadlines can postpone a failed recheck.',
                retryInitialMs:
                  'Initial backoff before retrying a failed external metadata verification for a VPN role. It grows after repeated failures and must be at most retryMaxMs.',
                retryMaxMs:
                  'Maximum calculated backoff between failed metadata verifications. Service pacing, cooldowns and longer Retry-After delays still take precedence.',
                ipifyIntervalMs:
                  'Minimum interval between requests to the independent exit IP service, shared by both VPN roles and preserved across worker restarts.',
                requestTimeoutMs: integer(
                  'Total timeout per external request, including its response body; maximum 15000 milliseconds. Responses are limited to 16 KiB.',
                  15000,
                  1,
                  15000,
                ),
                ifconfigIntervalMs: integer(
                  'Minimum interval between our ifconfig.co requests across both VPNs; cannot be less than one minute.',
                  60000,
                  60000,
                  2147483647,
                ),
                maxAgeMs: integer(
                  'Maximum age of a recovered exit without successful verification; at most 60000 milliseconds.',
                  60000,
                  1,
                  60000,
                ),
              }),
            },
          ),
        },
      ),
      debug: object(
        'On-demand worker observations in the terminal dashboard. Object; omission uses defaults. Observations are capped at 64 KiB per snapshot and cover one active crawl plus its latest observed outcome. Bodies, cookies, credentials, headers, screenshots, traces and history are excluded.',
        {
          ...describeIntegers(diagnosticDefaults, {
            creepjsTimeoutMs:
              'Navigation timeout for each CreepJS diagnostic page and its page-specific readiness wait. The whole diagnostic shares chromler.crawlDeadlineMs.',
            sannysoftTimeoutMs:
              'Navigation timeout for the Sannysoft diagnostic page. The diagnostic remains bounded by chromler.crawlDeadlineMs.',
            httpTimeoutMs:
              'Time the terminal dashboard waits for a single local diagnostic snapshot, including the response body.',
            demandRetentionMs:
              'How long dashboard observations are retained after the last snapshot request. Polling renews that window.',
          }),
          enabled: {
            type: 'boolean',
            default: false,
            description:
              'Permit worker /debug/snapshot; boolean, default false. False returns 404 and collects nothing. True collects only on demand from the terminal Diagnostics view or an explicit local GET. Earlier crawl activity cannot be recovered when attaching mid-crawl. Apply the debug group after edits.',
          },
          pollIntervalMs: integer(
            'Terminal dashboard polling interval; integer milliseconds, default 1000, range 1000–5000. The Diagnostics view requests observations at this interval. Collection expires after debug.demandRetentionMs without demand.',
            1000,
            1000,
            5000,
          ),
        },
      ),
    },
    ['version', 'vpns', 'chromler'],
  ),
}
