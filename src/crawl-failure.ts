export type CrawlProgress = {
  phase: string
  headersMs?: number
  upstreamStatus?: number
  upstreamStatusText?: string
  cfRay?: string
}

/** Keep the status and validated Ray ID together across redirects and later navigations. */
export function recordMainResponse(
  progress: CrawlProgress,
  status: number,
  statusText: string,
  ray: string | undefined,
): void {
  progress.upstreamStatus = status
  progress.upstreamStatusText = statusText
  if (ray && /^[0-9a-f]{16}(?:-[a-z]{3})?$/i.test(ray)) progress.cfRay = ray
  else delete progress.cfRay
}

type FailureContext = Partial<CrawlProgress> & { originalError?: ErrorCause }

const contexts = new WeakMap<object, FailureContext>()

/** Keep response context without changing the exception identity used by retries and VPN recovery. */
export function rememberCrawlFailure(error: unknown, context: FailureContext): unknown {
  if (typeof error === 'object' && error !== null) contexts.set(error, { ...contexts.get(error), ...context })
  return error
}

export function crawlFailureContext(error: unknown): FailureContext {
  return typeof error === 'object' && error !== null ? (contexts.get(error) ?? {}) : {}
}

/** Error messages can include target credentials, signed URLs or authentication headers. */
export function publicErrorMessage(message: string): string {
  return message
    .replace(/https?:\/\/[^\s<>"'`]+/gi, '[redacted URL]')
    .replace(/\b(?:proxy-authorization|authorization|set-cookie|cookie)\s*[:=][^\r\n]*/gi, '[redacted header]')
    .replace(
      /\b(?:password|passwd|token|secret|api[_-]?key)\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s;,]+)/gi,
      '[redacted credential]',
    )
    .replace(/\p{Cc}+/gu, ' ')
    .slice(0, 1024)
}

type ErrorCause = { name: string; message: string; code?: string; cause?: ErrorCause }

export function originalErrorDetails(error: unknown, depth = 0): ErrorCause | undefined {
  if (!(error instanceof Error)) return undefined
  const cause = depth < 2 ? originalErrorDetails(error.cause, depth + 1) : undefined
  return {
    name: publicErrorMessage(error.name).slice(0, 64),
    message: publicErrorMessage(error.message),
    ...('code' in error && typeof error.code === 'string' && /^[A-Z][A-Z0-9_]{0,63}$/.test(error.code)
      ? { code: error.code }
      : {}),
    ...(cause ? { cause } : {}),
  }
}
