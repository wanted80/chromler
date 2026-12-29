import { mkdtemp, open, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { TimeoutError, type CDPSession, type HTTPRequest, type HTTPResponse, type Page, type Protocol } from 'puppeteer'
import { CrawlContentError } from './content-validation.ts'
import { abortable } from './deadline.ts'

type Paused = Protocol.Fetch.RequestPausedEvent
export const MAX_DOCUMENT_BYTES = 5 * 1024 * 1024

/** IO.read EOF alone also occurs on a broken connection. For responses without a comparable
 * byte count, let Chromium finish the original transfer as an inert, context-local attachment.
 * Only a completed transfer may be handed back to the document interceptor. */
async function download(
  page: Page,
  client: CDPSession,
  event: Paused,
  retryAfterMs: number | null,
  signal: AbortSignal,
): Promise<Buffer> {
  const { url } = event.request
  const browserContextId = page.browserContext().id
  if (!browserContextId) throw new Error('Document capture requires an isolated browser context')
  const browser = await page.browser().target().createCDPSession()
  const directory = await mkdtemp(join(tmpdir(), 'chromler-transfer-'))
  const incomplete = () =>
    new CrawlContentError('CONTENT_MISMATCH', url, 'The response is incomplete', retryAfterMs, event.responseStatusCode)
  const tooLarge = () =>
    new CrawlContentError('CONTENT_TOO_LARGE', url, 'Response exceeds 5 MiB', retryAfterMs, event.responseStatusCode)
  let id: string | undefined
  try {
    const promise = new Promise<string>((resolve, reject) => {
      browser.on('Browser.downloadWillBegin', ({ frameId, url: source, guid }) => {
        if (frameId === event.frameId && source === url + (event.request.urlFragment ?? '') && !id) id = guid
      })
      browser.on('Browser.downloadProgress', ({ guid, receivedBytes, state }) => {
        if (guid !== id) return
        if (receivedBytes > MAX_DOCUMENT_BYTES) reject(tooLarge())
        else if (state === 'completed') resolve(guid)
        else if (state === 'canceled') reject(incomplete())
      })
    })
    await browser.send('Browser.setDownloadBehavior', {
      browserContextId,
      behavior: 'allowAndName',
      downloadPath: directory,
      eventsEnabled: true,
    })
    signal.throwIfAborted()
    const [, guid] = await Promise.all([
      client.send('Fetch.continueResponse', {
        requestId: event.requestId,
        responseCode: 200,
        responsePhrase: 'OK',
        responseHeaders: [{ name: 'Content-Disposition', value: 'attachment' }],
      }),
      abortable(promise, signal),
    ])
    id = undefined
    const file = await open(join(directory, guid), 'r')
    try {
      if ((await file.stat()).size > MAX_DOCUMENT_BYTES) throw tooLarge()
      return await file.readFile()
    } finally {
      await file.close()
    }
  } finally {
    if (id) await browser.send('Browser.cancelDownload', { browserContextId, guid: id }).catch(() => undefined)
    await browser.send('Browser.setDownloadBehavior', { browserContextId, behavior: 'deny' }).catch(() => undefined)
    await browser.detach().catch(() => undefined)
    await rm(directory, { recursive: true, force: true })
  }
}

export function documentTransfers(page: Page, client: CDPSession, closing: AbortSignal, timeoutMs: number) {
  let pending: Promise<HTTPResponse | null> | undefined
  let started = Date.now()
  let replay: { event: Paused; bytes: Buffer } | undefined
  let local: { event: Paused; bytes: Buffer } | undefined

  async function capture(event: Paused, retryAfterMs: number | null) {
    // Both phases share the original navigation deadline and report its full timeout.
    const deadline = new AbortController()
    const signal = AbortSignal.any([closing, deadline.signal])
    const timer = timeoutMs
      ? setTimeout(
          () => deadline.abort(new TimeoutError(`Navigation timeout of ${timeoutMs} ms exceeded`)),
          Math.max(1, started + timeoutMs - Date.now()),
        )
      : undefined
    try {
      const bytes = await download(page, client, event, retryAfterMs, signal)
      signal.throwIfAborted()
      replay = { event, bytes }
      // The request handler answers this navigation locally. No second upstream request is made.
      const response = await abortable(
        page.goto(event.request.url + (event.request.urlFragment ?? ''), {
          waitUntil: 'domcontentloaded',
          timeout: 0,
        }),
        signal,
      )
      if (replay || local) throw new Error('Local document was not delivered')
      return response
    } finally {
      clearTimeout(timer)
    }
  }

  return {
    started: () => {
      if (!pending) started = Date.now()
    },
    receive: async (event: Paused, retryAfterMs: number | null) => {
      if (pending) throw new Error('Overlapping main document transfers')
      pending = capture(event, retryAfterMs)
      try {
        await pending
      } finally {
        pending = undefined
        replay = undefined
        local = undefined
      }
    },
    // The original navigation reports ERR_ABORTED when Chromium hands it to the download manager.
    pending: () => pending,
    respond: (request: HTTPRequest) => {
      if (!replay) return undefined
      if (request.url().split('#', 1)[0] !== replay.event.request.url) throw new Error('Unexpected local navigation')
      local = replay
      replay = undefined
      return request.respond({ status: 200, contentType: 'text/html', body: '<!doctype html>' })
    },
    take: (event: Paused) => {
      if (!local) return undefined
      if (event.request.url !== local.event.request.url) throw new Error('Unexpected local response')
      const result = local
      local = undefined
      return result
    },
  }
}
