import { setTimeout as delay } from 'node:timers/promises'

import { type HTTPResponse, type Page, ProtocolError, TimeoutError } from 'puppeteer'

import { CrawlContentError, validatePageContent } from './content-validation.ts'
import { browserTimingDefaults } from './operational-settings.ts'

const RETRYABLE_HTTP_STATUSES = new Set([500, 502, 503, 504, 522])
export const MAX_RETRY_DELAY_MS = browserTimingDefaults.maxRetryDelayMs

export class CrawlHttpError extends Error {
  readonly status: number
  readonly url: string
  readonly retryAfterMs: number | null
  readonly statusText: string

  constructor(
    response: Pick<HTTPResponse, 'status' | 'statusText' | 'headers' | 'url'>,
    readonly incomplete = false,
  ) {
    const status = response.status()
    const retryAfterMs = parseRetryAfter(response.headers()['retry-after'])
    const retryAdvice =
      status === 403 || status === 429 ? '; stop requests to this site and review its access limits' : ''
    super(`Failed to load page: ${status} ${response.statusText()}${retryAdvice}`)
    this.name = 'CrawlHttpError'
    this.status = status
    this.url = response.url()
    this.retryAfterMs = retryAfterMs
    this.statusText = response.statusText()
  }
}

export function parseRetryAfter(value: string | undefined, nowMs: number = Date.now()): number | null {
  if (!value?.trim()) {
    return null
  }

  const trimmedValue = value.trim()
  if (/^\d+$/.test(trimmedValue)) {
    // An enormous server delay must stop retries, never wrap Node's timer to 1ms.
    return Math.min(Number(trimmedValue) * 1000, Number.MAX_SAFE_INTEGER)
  }

  // HTTP-date uses a named month; reject numeric strings Date.parse accepts as years.
  const parsedDate = /[a-z]/i.test(trimmedValue) ? Date.parse(trimmedValue) : NaN
  return Number.isFinite(parsedDate) ? Math.max(0, parsedDate - nowMs) : null
}

export function canRetry(error: unknown, maxRetryDelayMs = MAX_RETRY_DELAY_MS): boolean {
  if (error instanceof CrawlHttpError) {
    return RETRYABLE_HTTP_STATUSES.has(error.status) && (error.retryAfterMs ?? 0) <= maxRetryDelayMs
  }

  return (
    error instanceof TimeoutError ||
    (error instanceof ProtocolError && error.message.startsWith('Page.navigate timed out.')) ||
    (error instanceof DOMException && error.name === 'TimeoutError') ||
    (error instanceof Error && /net::ERR_(CONNECTION_(RESET|CLOSED)|TIMED_OUT|NETWORK_CHANGED)\b/.test(error.message))
  )
}

/** Keep the main document's HTTP denial when the transport times out or Chromium races its cleanup. */
export function navigationFailure(error: unknown, pending?: CrawlHttpError): unknown {
  if (!pending || error instanceof CrawlHttpError) return error
  // Chromium can discard the interception before Fetch.failRequest aborts a stalled transfer.
  const expiredAbort =
    error instanceof ProtocolError && error.message === 'Protocol error (Fetch.failRequest): Invalid InterceptionId.'
  return expiredAbort || canRetry(error) ? pending : error
}

export async function navigateWithRetries(
  page: Page,
  url: string,
  options: {
    pageLoadTimeoutMs: number
    retries: number
    signal?: AbortSignal
    retryDelayMs?: number
    maxRetryDelayMs?: number
    pendingDenial?: () => CrawlHttpError | undefined
    transfer?: () => Promise<HTTPResponse | null> | undefined
  },
): Promise<HTTPResponse> {
  for (let attempt = 0; ; attempt += 1) {
    try {
      options.signal?.throwIfAborted()
      const response = await page
        .goto(url, {
          waitUntil: 'domcontentloaded',
          timeout: options.pageLoadTimeoutMs,
        })
        .catch((error: unknown) => {
          const transfer = options.transfer?.()
          if (transfer && error instanceof Error && error.message.includes('net::ERR_ABORTED')) return transfer
          throw error
        })

      if (!response) {
        throw new Error('Failed to load page: No response received')
      }

      if (response.headers()['cf-mitigated'] === 'challenge') {
        throw new CrawlContentError(
          'SITE_CHALLENGE',
          response.url(),
          'The site returned a browser challenge; stop requests and review access with the site operator',
          parseRetryAfter(response.headers()['retry-after']),
          response.status(),
        )
      }

      // Chromium can expose the 304 revalidation status while loading the cached document.
      if (!response.ok() && response.status() !== 304) {
        // Error documents can contain the same challenge markup as a successful response.
        validatePageContent(
          await page.content(),
          response.url(),
          undefined,
          parseRetryAfter(response.headers()['retry-after']),
        )
        throw new CrawlHttpError(response)
      }

      return response
    } catch (caught) {
      const error = navigationFailure(caught, options.pendingDenial?.())
      if (attempt >= options.retries || !canRetry(error, options.maxRetryDelayMs)) {
        throw error
      }

      const retryAfterMs = error instanceof CrawlHttpError ? error.retryAfterMs : null
      await delay(
        Math.max(
          Math.min((options.retryDelayMs ?? 1000) * 2 ** attempt, options.maxRetryDelayMs ?? MAX_RETRY_DELAY_MS),
          retryAfterMs ?? 0,
        ),
        undefined,
        { signal: options.signal },
      )
    }
  }
}
