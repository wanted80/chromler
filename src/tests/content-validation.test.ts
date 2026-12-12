import assert from 'node:assert/strict'
import { test } from 'node:test'

import { CrawlContentError, validatePageContent } from '../content-validation.ts'

await test('explicit access-denied and HTTP 200 challenge pages are rejected', () => {
  for (const html of [
    '<title>Just a moment...</title>',
    '<h1>Access Denied</h1>',
    '<div id="px-captcha"></div>',
    '<form id="challenge-form"></form>',
  ]) {
    assert.throws(
      () => validatePageContent(html, 'https://example.test'),
      (error: unknown) => error instanceof CrawlContentError && error.code === 'SITE_CHALLENGE',
    )
  }
})

await test('ordinary pages mentioning CAPTCHA do not become false challenges', () => {
  validatePageContent(
    '<title>Catalog</title><main><script src="captcha.js"></script><p>About access denied errors</p></main>',
    'https://example.test',
    'main',
  )
  assert.throws(
    () => validatePageContent('<h1>Empty catalog</h1>', 'https://example.test', '[data-item-id]'),
    /expected content/,
  )
  assert.throws(() => validatePageContent('<h1>Page</h1>', 'https://example.test', '['), /selector is invalid/)
})

await test('selectors must match elements in the response document', () => {
  const html = '<main><p data-item="42">Item</p></main>'
  validatePageContent(html, 'https://example.test', 'main > p[data-item="42"]:first-child')
  for (const selector of ['section', '<section>', '<main></main>', '[']) {
    assert.throws(
      () => validatePageContent(html, 'https://example.test', selector),
      (error: unknown) => error instanceof CrawlContentError && error.code === 'CONTENT_MISMATCH',
    )
  }
})
