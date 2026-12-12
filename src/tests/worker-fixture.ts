// Run only in Docker with --network none. Translate API HTTPS origins to local HTTP fixtures
// while exercising the real worker guards without relaxing production request validation.
import { createChromlerSession, type CrawlRequestOptions, CrawlHttpError, CrawlContentError } from '../chromler.ts'

import { createWorker, type WorkerOptions } from '../worker.ts'
import { getBrowserProfileCountry } from '../browser-profiles/countries.ts'
import { setTimeout as delay } from 'node:timers/promises'

/** Keep cold Chromium startup outside fixtures that measure a navigation or response deadline. */
export async function waitForFixtureBrowser(worker: Awaited<ReturnType<typeof createWorker>>) {
  const deadline = Date.now() + 5000
  while (!worker.browserStatus().ready) {
    if (Date.now() >= deadline) throw new Error('Fixture browser did not become ready')
    await delay(10)
  }
}

/** One real HTTP coordinator and a loopback browser fixture, with deterministic VPN evidence. */
export async function startFixtureWorker(local: string, options: Partial<WorkerOptions> = {}) {
  const origin = 'https://fixture.test'
  const worker = await createWorker({
    minIntervalMs: 0,
    schedulerIntervalMs: 5,
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands')! }),
    createSession: () =>
      createWorkerFixtureSession(new Map([[origin, new URL(local).origin]]), {
        fingerprintProfileId: 'windows11-nl-1920',
      }),
    ...options,
  })
  await new Promise<void>((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
  const address = worker.server.address()
  if (!address || typeof address === 'string') throw new Error('Missing fixture port')
  return { origin, port: String(address.port), close: worker.close }
}

function translateUrl(value: string, origins: ReadonlyMap<string, string>): string {
  const url = new URL(value)
  const replacement = origins.get(url.origin)
  return replacement ? replacement + url.pathname + url.search + url.hash : value
}

export async function createWorkerFixtureSession(
  origins: ReadonlyMap<string, string>,
  options: CrawlRequestOptions = {},
): Promise<Awaited<ReturnType<typeof createChromlerSession>>> {
  const session = await createChromlerSession({
    retries: 0,
    ...options,
    fingerprintProfileId: options.fingerprintProfile ? undefined : (options.fingerprintProfileId ?? 'native'),
  })
  const originalOrigins = new Map([...origins].map(([original, local]) => [local, original]))
  return {
    ...session,
    crawl: async (url, overrides = {}) => {
      const result = await session
        .crawl(translateUrl(url, origins), {
          ...overrides,
          navigationGuard: (target) => overrides.navigationGuard?.(translateUrl(target, originalOrigins)),
          requestGuard: (target) => overrides.requestGuard?.(translateUrl(target, originalOrigins)),
          onRetryAfter: async (source, destination, waitMs, main) =>
            overrides.onRetryAfter?.(
              translateUrl(source, originalOrigins),
              destination === null ? null : translateUrl(destination, originalOrigins),
              waitMs,
              main,
            ),
          onResourceError: (error) => {
            Object.defineProperty(error, 'url', { value: translateUrl(error.url, originalOrigins) })
            return overrides.onResourceError?.(error)
          },
        })
        .catch((error: unknown) => {
          // Keep denial metadata in the same API origins used by the worker's persisted policy.
          if (error instanceof CrawlHttpError || error instanceof CrawlContentError)
            Object.defineProperty(error, 'url', { value: translateUrl(error.url, originalOrigins) })
          throw error
        })
      return {
        ...result,
        targetUrl: translateUrl(result.targetUrl, originalOrigins),
        finalUrl: translateUrl(result.finalUrl, originalOrigins),
      }
    },
  }
}

/** Low-level browser tests use only loopback fixtures, independent of the public worker client. */
export async function crawlFixture(url: string, options: CrawlRequestOptions = {}) {
  if (new URL(url).hostname !== '127.0.0.1') throw new Error('Expected a loopback fixture')
  const session = await createChromlerSession(options)
  try {
    return await session.crawl(url)
  } finally {
    await session.close()
  }
}
