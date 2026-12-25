import { parseHtml } from './internal/html.ts'

export class CrawlContentError extends Error {
  constructor(
    readonly code: 'SITE_CHALLENGE' | 'CONTENT_MISMATCH' | 'CONTENT_TOO_LARGE',
    readonly url: string,
    message: string,
    readonly retryAfterMs: number | null = null,
    readonly status?: number,
  ) {
    super(message)
    this.name = 'CrawlContentError'
  }
}

/** Recognize explicit challenge pages, not incidental CAPTCHA scripts on real pages. */
export function validatePageContent(
  html: string,
  url: string,
  expectedSelector?: string,
  retryAfterMs: number | null = null,
): void {
  const doc = parseHtml(html)
  const title = Array.from(doc.querySelectorAll('title'), (element) => element.textContent)
    .join('')
    .trim()
  const heading = doc.querySelector('h1')?.textContent.trim() ?? ''
  const denialHeading =
    /^(access denied|just a moment(?:\.\.\.)?|attention required!?|verify (?:that )?you are human|robot or human\??|pardon our interruption|request (?:blocked|rejected))$/i
  const explicitChallenge = doc.querySelector(
    '#challenge-form, #cf-challenge-running, #px-captcha, form[action*="/cdn-cgi/challenge-platform/"]',
  )
  if (denialHeading.test(title) || denialHeading.test(heading) || explicitChallenge) {
    throw new CrawlContentError(
      'SITE_CHALLENGE',
      url,
      'The site returned an access-denied or challenge page; stop requests and review access',
      retryAfterMs,
    )
  }
  if (expectedSelector) {
    let matched: boolean
    try {
      matched = doc.querySelector(expectedSelector) !== null
    } catch {
      throw new CrawlContentError('CONTENT_MISMATCH', url, 'The expected content selector is invalid', retryAfterMs)
    }
    if (!matched) {
      throw new CrawlContentError(
        'CONTENT_MISMATCH',
        url,
        'The page does not contain the expected content; do not treat it as a successful crawl',
        retryAfterMs,
      )
    }
  }
}
