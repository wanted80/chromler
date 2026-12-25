import { JSDOM } from 'jsdom'

// Use a detached document per response. Captured pages must never run scripts
// or load subresources during validation or report extraction.
const { DOMParser } = new JSDOM().window
const parser = new DOMParser()

export function parseHtml(html: string): Document {
  return parser.parseFromString(html, 'text/html')
}
