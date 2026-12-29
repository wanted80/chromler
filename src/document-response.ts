import { setTimeout as delay } from 'node:timers/promises'
import type { CDPSession, Page, Protocol } from 'puppeteer'

import { CrawlContentError, tryReadJsonContent, validatePageContent } from './content-validation.ts'
import { recordMainResponse, type CrawlProgress } from './crawl-failure.ts'
import { documentTransfers, MAX_DOCUMENT_BYTES } from './document-transfer.ts'
import { decodeJsonBody } from './json-encoding.ts'
import { CrawlHttpError, parseRetryAfter } from './navigation.ts'

type DirectResponse = {
  content: string
  contentType: string
  encoding?: 'base64'
  finalUrl: string
  status: number
}

/** Bound each read before materializing the document. */
async function readBody(
  client: CDPSession,
  requestId: string,
  url: string,
  expectedSize: number,
  retryAfterMs: number | null,
): Promise<Buffer> {
  if (expectedSize > MAX_DOCUMENT_BYTES)
    throw new CrawlContentError('CONTENT_TOO_LARGE', url, 'Response exceeds 5 MiB', retryAfterMs)
  const { stream } = await client.send('Fetch.takeResponseBodyAsStream', { requestId })
  try {
    const chunks: Buffer[] = []
    let size = 0
    for (;;) {
      const chunk = await client.send('IO.read', { handle: stream, size: 65536 })
      const bytes = Buffer.from(chunk.data, chunk.base64Encoded ? 'base64' : 'utf8')
      size += bytes.length
      if (size > MAX_DOCUMENT_BYTES)
        throw new CrawlContentError('CONTENT_TOO_LARGE', url, 'Response exceeds 5 MiB', retryAfterMs)
      chunks.push(bytes)
      if (chunk.eof) {
        if (size !== expectedSize)
          throw new CrawlContentError('CONTENT_MISMATCH', url, 'The response is incomplete', retryAfterMs)
        return Buffer.concat(chunks, size)
      }
    }
  } finally {
    await client.send('IO.close', { handle: stream }).catch(() => {
      /* Cancellation may already have closed the page and its streams. */
    })
  }
}

/** Check responses and capture direct downloads before Chromium renders them. */
export async function captureDocumentResponse(
  page: Page,
  { expectedSelector, responseType }: { expectedSelector?: string; responseType?: 'json' },
  fail: (error: unknown) => void,
  onResourceError: (error: CrawlHttpError | CrawlContentError) => Promise<void>,
  progress: CrawlProgress,
  setPhase: (phase: string) => void,
  timeoutMs: number,
  onRetryAfter?: (source: string, destination: string | null, delayMs: number, mainDocument: boolean) => Promise<void>,
) {
  const client = await page.createCDPSession()
  const { frameTree } = await client.send('Page.getFrameTree')
  // Only a committed loader can identify which main response owns the rendered DOM.
  const documents = new Map<string, { response: Protocol.Network.Response; headersMs?: number }>()
  const timings = new Map<string, { startedAt: number; headersMs?: number }>()
  const closing = new AbortController()
  const transfers = documentTransfers(page, client, closing.signal, timeoutMs)
  let mainRequest: string | undefined
  let pendingDenial: CrawlHttpError | undefined
  client.on('Network.requestWillBeSent', (event) => {
    if (event.type !== 'Document' || event.frameId !== frameTree.frame.id) return
    if (!event.redirectResponse) {
      transfers.started()
      timings.set(event.requestId, { startedAt: performance.now() })
    }
    mainRequest = event.requestId
    pendingDenial = undefined
  })
  client.on('Network.responseReceived', (event) => {
    if (event.type !== 'Document' || event.frameId !== frameTree.frame.id) return
    documents.set(event.loaderId, { response: event.response, headersMs: timings.get(event.requestId)?.headersMs })
  })
  await client.send('Network.enable')
  let result: DirectResponse | undefined
  let failure: unknown
  let detected = false
  const pending = new Set<Promise<void>>()
  client.on('Fetch.requestPaused', (paused) => {
    const processResponse = async () => {
      const mainDocument = paused.resourceType === 'Document' && paused.frameId === frameTree.frame.id
      if (mainDocument && paused.responseErrorReason && transfers.pending()) {
        // Propagating a resumable error can make Chromium retry outside the worker's budget.
        await client.send('Fetch.failRequest', { requestId: paused.requestId, errorReason: 'Aborted' })
        return
      }
      const local = mainDocument && !paused.responseErrorReason ? transfers.take(paused) : undefined
      const event = local ? { ...local.event, requestId: paused.requestId, networkId: paused.networkId } : paused
      const headers = Object.fromEntries(
        (event.responseHeaders ?? []).map(({ name, value }) => [name.toLowerCase(), value]),
      )
      const contentType = headers['content-type']?.split(';', 1)[0].trim().toLowerCase() ?? ''
      const status = event.responseStatusCode ?? 0
      const timing = mainDocument && event.networkId ? timings.get(event.networkId) : undefined
      if (mainDocument && status) {
        // Use the original headers on replay. The body download can outlast the header wait.
        if (timing)
          timing.headersMs = local
            ? timings.get(local.event.networkId ?? '')?.headersMs
            : Math.round(performance.now() - timing.startedAt)
        recordMainResponse(progress, status, event.responseStatusText ?? '', headers['cf-ray'])
      }
      const retryAfterMs = parseRetryAfter(headers['retry-after'])
      const response = {
        status: () => status,
        statusText: () => event.responseStatusText ?? '',
        headers: () => headers,
        url: () => event.request.url,
      }
      if (mainDocument && status >= 400 && (!event.networkId || event.networkId === mainRequest))
        pendingDenial = new CrawlHttpError(response, true)
      // Puppeteer's response event can arrive after page scripts have started another request.
      // Keep the response paused here until its policy has been checked.
      let refusal: CrawlHttpError | CrawlContentError | undefined
      if (headers['cf-mitigated'] === 'challenge') {
        refusal = new CrawlContentError(
          'SITE_CHALLENGE',
          event.request.url,
          'The site returned a browser challenge; stop requests and review access',
          retryAfterMs,
          status,
        )
      } else if (status === 403 || status === 429 || (!mainDocument && status >= 400 && retryAfterMs !== null)) {
        refusal = new CrawlHttpError(response)
      }
      if (refusal) {
        if (mainDocument) throw refusal
        // A denied dependency must not discard successful main-page content or retry the resource.
        await onResourceError(refusal)
        await client.send('Fetch.failRequest', { requestId: event.requestId, errorReason: 'BlockedByClient' })
        return
      }
      const redirect = [301, 302, 303, 307, 308].includes(status) && !!headers.location
      if (!local && !redirect && retryAfterMs) await onRetryAfter?.(event.request.url, null, retryAfterMs, mainDocument)
      if (redirect && retryAfterMs) {
        const destination = URL.parse(headers.location, event.request.url)?.href ?? null
        await onRetryAfter?.(event.request.url, destination, retryAfterMs, mainDocument)
        if (!destination) throw new Error('Invalid redirect destination')
        // Keep Chromium paused. Chunk long waits so Node's timer cannot overflow.
        let remaining = retryAfterMs
        while (remaining > 0) {
          const interval = Math.min(remaining, 2147483647)
          await delay(interval, undefined, { signal: closing.signal })
          remaining -= interval
        }
      }
      const json = responseType === 'json'
      if (mainDocument && json && status >= 200 && status < 300) {
        if (status === 204 || status === 205)
          throw new CrawlContentError('CONTENT_MISMATCH', event.request.url, 'The JSON response is empty', retryAfterMs)
        // A byte range can itself be valid JSON, for example the first digits of a longer number.
        if (status === 206 || headers['content-range'] !== undefined)
          throw new CrawlContentError(
            'CONTENT_MISMATCH',
            event.request.url,
            'The JSON response is incomplete',
            retryAfterMs,
            status,
          )
      }
      if (!mainDocument || status < 200 || [204, 205, 304].includes(status) || redirect || !event.responseHeaders) {
        await client.send('Fetch.continueRequest', { requestId: event.requestId })
        return
      }
      const direct = json || /^image\/[a-z0-9.+-]+$/.test(contentType)
      const expectedSize =
        !headers['transfer-encoding'] &&
        (json || !headers['content-encoding'] || headers['content-encoding'] === 'identity') &&
        /^\d+$/.test(headers['content-length'] ?? '')
          ? Number(headers['content-length'])
          : null
      if (!local && expectedSize === null) {
        if (direct) {
          detected = true
          setPhase('response-body')
        }
        await transfers.receive(event, retryAfterMs)
        return
      }
      const body = () =>
        local?.bytes ?? readBody(client, event.requestId, event.request.url, expectedSize!, retryAfterMs)
      if (!direct) {
        // A document sandbox without allow-popups also covers links, nested frames and user gestures.
        const sandbox =
          'sandbox allow-same-origin allow-forms allow-modals allow-downloads allow-pointer-lock allow-presentation allow-orientation-lock allow-top-navigation'
        // Chromium applies the amended headers only when fulfillment includes the body.
        const bytes = await body()
        await client.send('Fetch.fulfillRequest', {
          requestId: event.requestId,
          responseCode: status,
          // CDP rejects an empty phrase. Chromium trims a single space back to the
          // original empty text, even for status codes without a default phrase.
          responsePhrase: event.responseStatusText || ' ',
          responseHeaders: [
            ...event.responseHeaders.filter(
              ({ name }) => !['content-length', 'transfer-encoding', 'content-encoding'].includes(name.toLowerCase()),
            ),
            {
              name: 'Content-Security-Policy',
              value: status >= 300 ? "default-src 'none'; sandbox" : sandbox + ' allow-scripts',
            },
          ],
          body: bytes.toString('base64'),
        })
        return
      }
      detected = true
      try {
        if (status < 300 && expectedSelector) {
          throw new CrawlContentError(
            'CONTENT_MISMATCH',
            event.request.url,
            json
              ? 'A JSON response cannot satisfy an expected HTML selector'
              : 'An image response cannot satisfy an expected HTML selector',
            retryAfterMs,
          )
        }
        const previousPhase = progress.phase
        setPhase('response-body')
        const received = await body()
        const bytes = json
          ? await decodeJsonBody(received, headers['content-encoding'], event.request.url, retryAfterMs)
          : received
        if (progress.phase === 'response-body') setPhase(previousPhase)
        const finalUrl = event.request.url + (event.request.urlFragment ?? '')
        if (json) {
          // A valid JSON error can contain HTML examples without being a challenge page.
          const content = tryReadJsonContent(bytes, finalUrl, retryAfterMs)
          if (status >= 300) throw new CrawlHttpError(response)
          if (content === undefined)
            throw new CrawlContentError(
              'CONTENT_MISMATCH',
              finalUrl,
              'Expected a valid UTF-8 JSON response',
              retryAfterMs,
            )
          result = { content, contentType: 'application/json', finalUrl, status }
        } else {
          if (contentType === 'image/svg+xml' || /^\s*</.test(bytes.subarray(0, 256).toString('utf8')))
            validatePageContent(bytes.toString('utf8'), finalUrl, undefined, retryAfterMs)
          if (status >= 300) throw new CrawlHttpError(response)
          if (!bytes.length)
            throw new CrawlContentError('CONTENT_MISMATCH', finalUrl, 'The image response is empty', retryAfterMs)
          result = { content: bytes.toString('base64'), encoding: 'base64', contentType, finalUrl, status }
        }
        progress.headersMs = timing?.headersMs
      } catch (error) {
        failure = error
      }
      // Keep the original bytes out of the renderer: SVG scripts and linked assets never execute.
      await client.send('Fetch.fulfillRequest', {
        requestId: event.requestId,
        responseCode: 200,
        responseHeaders: [{ name: 'Content-Type', value: 'text/html; charset=utf-8' }],
        body: Buffer.from('<!doctype html><html><body></body></html>').toString('base64'),
      })
    }
    const operation = processResponse()
      .catch((error) => {
        failure ??= error
        fail(error)
      })
      .finally(() => pending.delete(operation))
    pending.add(operation)
  })
  await client.send('Fetch.enable', { patterns: [{ requestStage: 'Response' }] })
  return {
    respond: transfers.respond,
    transfer: transfers.pending,
    document: async () => {
      await transfers.pending()
      const {
        frameTree: { frame },
      } = await client.send('Page.getFrameTree')
      const document = documents.get(frame.loaderId)
      if (!document) throw new Error('Missing response for the committed main document')
      return { loader: frame.loaderId, url: frame.url + (frame.urlFragment ?? ''), ...document }
    },
    detected: () => detected,
    pendingDenial: () => pendingDenial,
    result: () => {
      if (failure) throw failure
      return result
    },
    close: async () => {
      closing.abort()
      // Closing the page interrupts a stalled stream; no request is repeated to retrieve the body.
      await client.detach().catch(() => {
        /* Page closure also detaches its protocol sessions. */
      })
      await Promise.all(pending)
    },
  }
}
