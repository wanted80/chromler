import { Agent, request, type IncomingMessage } from 'node:http'
import type { CrawlResult } from './chromler.ts'
import { publicErrorMessage } from './crawl-failure.ts'

export const crawlResultType = 'application/vnd.chromler.crawl+json'
const requestKeys = new Set([
  'allowedOrigins',
  'extraBlockStatuses',
  'pageLoadTimeoutMs',
  'expectedSelector',
  'responseType',
  'signal',
])
export type WorkerCrawlOptions = {
  allowedOrigins?: readonly string[]
  extraBlockStatuses?: readonly number[]
  pageLoadTimeoutMs?: number
  expectedSelector?: string
  responseType?: 'json'
  signal?: AbortSignal
}

/** Submit once to the local coordinator, which owns retries, deadlines and site state. */
export async function crawl(targetUrl: string, options: WorkerCrawlOptions = {}): Promise<CrawlResult> {
  if (Object.keys(options).some((key) => !requestKeys.has(key)))
    throw new Error('Browser and retry settings must be configured on the worker')
  let url: URL
  try {
    url = new URL(targetUrl)
  } catch {
    throw new Error('Invalid crawl URL')
  }
  if (options.pageLoadTimeoutMs !== undefined && !Number.isSafeInteger(options.pageLoadTimeoutMs))
    throw new Error('Crawl timeout must be a whole number of milliseconds')
  const body = JSON.stringify({
    url: url.href,
    allowedOrigins: options.allowedOrigins ?? [url.origin],
    extraBlockStatuses: options.extraBlockStatuses,
    timeoutMs: options.pageLoadTimeoutMs,
    expectedSelector: options.expectedSelector,
    responseType: options.responseType,
  })
  const port = Number(process.env.CHROMLER_API_PORT ?? 3000)
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('Invalid local worker port')
  const agent = new Agent({ proxyEnv: {}, keepAlive: false })
  try {
    const response = await new Promise<IncomingMessage>((resolve, reject) => {
      const call = request(
        {
          host: '127.0.0.1',
          port,
          path: '/crawl',
          method: 'POST',
          signal: options.signal,
          agent,
          headers: {
            Accept: crawlResultType,
            'Content-Type': 'application/json',
            'Content-Length': Buffer.byteLength(body),
          },
        },
        resolve,
      )
      call.once('error', reject)
      call.end(body)
    })
    const chunks: Buffer[] = []
    let size = 0
    for await (const chunk of response) {
      const bytes = Buffer.from(chunk as Uint8Array)
      size += bytes.length
      if (size > 32 * 1024 * 1024) throw new Error('Local worker response exceeded the size limit')
      chunks.push(bytes)
    }
    let result: (CrawlResult & { error?: { code: string; message: string; retryAfterMs: number | null } }) | null
    try {
      result = JSON.parse(Buffer.concat(chunks).toString('utf8')) as typeof result
    } catch {
      throw new Error('Unexpected response from the local worker')
    }
    if (response.statusCode !== 200 || !result?.browserRuntimeInfo) {
      if (typeof result?.error?.message !== 'string') throw new Error('Unexpected response from the local worker')
      throw Object.assign(new Error(publicErrorMessage(result.error.message)), {
        code: result.error.code,
        retryAfterMs: result.error.retryAfterMs,
      })
    }
    return result
  } finally {
    agent.destroy()
  }
}
