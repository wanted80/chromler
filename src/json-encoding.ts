import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { promisify } from 'node:util'
import { brotliDecompress, gunzip, inflate, zstdDecompress } from 'node:zlib'
import type { Browser } from 'puppeteer'
import { CrawlContentError } from './content-validation.ts'
import { MAX_DOCUMENT_BYTES } from './document-transfer.ts'

type Decoder = (bytes: Buffer, options: { maxOutputLength: number; info: true }) => Promise<unknown>
const decoders = new Map<string, Decoder>([
  ['gzip', promisify(gunzip)],
  ['x-gzip', promisify(gunzip)],
  ['deflate', promisify(inflate)],
  ['br', promisify(brotliDecompress)],
  ['zstd', promisify(zstdDecompress)],
])
const prefix = 'x-chromler-'

// Chromium can deliver a valid JSON prefix at EOF without checking the gzip trailer.
// Tag the encoding before automatic decoding, while leaving the original request,
// response status and policy headers intact. The rules have no scripts or request data.
const manifest = {
  manifest_version: 3,
  name: 'Chromler JSON transfer',
  version: '1',
  permissions: ['declarativeNetRequestWithHostAccess'],
  host_permissions: ['https://*/*', 'http://*/*'],
  declarative_net_request: { rule_resources: [{ id: 'encoding', enabled: true, path: 'rules.json' }] },
}
const rules = [...decoders.keys()].map((encoding, index) => ({
  id: index + 1,
  condition: {
    resourceTypes: ['main_frame'],
    responseHeaders: [{ header: 'content-encoding', values: [encoding] }],
  },
  action: {
    type: 'modifyHeaders',
    responseHeaders: [{ header: 'content-encoding', operation: 'set', value: prefix + encoding }],
  },
}))

/** Chromium writes its rules index beside the manifest, so use a private writable directory. */
export async function installJsonEncodingRules(browser: Browser) {
  const directory = await mkdtemp(join(tmpdir(), 'chromler-json-'))
  const cleanup = () => rm(directory, { recursive: true, force: true })
  try {
    await writeFile(join(directory, 'manifest.json'), JSON.stringify(manifest))
    await writeFile(join(directory, 'rules.json'), JSON.stringify(rules))
    const extension = await browser.installExtension(directory, { enabledInIncognito: true })
    return async () => {
      try {
        await browser.uninstallExtension(extension)
      } finally {
        await cleanup()
      }
    }
  } catch (error) {
    await cleanup()
    throw error
  }
}

export async function decodeJsonBody(
  bytes: Buffer,
  encoding: string | undefined,
  url: string,
  retryAfterMs: number | null,
): Promise<Buffer> {
  if (!encoding || encoding.toLowerCase() === 'identity') return bytes
  const decode = encoding.startsWith(prefix) && decoders.get(encoding.slice(prefix.length))
  if (decode) {
    try {
      // Node's info mode exposes consumed input. Strict single-stream mode would reject valid gzip members.
      const { buffer, engine } = (await decode(bytes, { maxOutputLength: MAX_DOCUMENT_BYTES, info: true })) as {
        buffer: Buffer
        engine: { bytesWritten: number }
      }
      if (engine.bytesWritten === bytes.length) return buffer
    } catch (error) {
      if (error instanceof Error && 'code' in error && error.code === 'ERR_BUFFER_TOO_LARGE')
        throw new CrawlContentError('CONTENT_TOO_LARGE', url, 'Response exceeds 5 MiB', retryAfterMs)
    }
  }
  throw new CrawlContentError('CONTENT_MISMATCH', url, 'Invalid or incomplete compressed JSON response', retryAfterMs)
}
