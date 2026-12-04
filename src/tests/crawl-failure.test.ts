import assert from 'node:assert/strict'
import { test } from 'node:test'
import { originalErrorDetails, publicErrorMessage } from '../crawl-failure.ts'

await test('public error messages redact credentials and URLs before returning bounded single-line text', () => {
  const message = publicErrorMessage(
    'net::ERR_TIMED_OUT at https://name:password@example.test/private?token=secret\n' +
      'Authorization: Bearer private-value\nCookie: session=private-cookie\n' +
      'password="private password" api_key=private-key token=private-token\n' +
      'x'.repeat(2000),
  )
  assert.match(message, /^net::ERR_TIMED_OUT at \[redacted URL\]/)
  assert.doesNotMatch(message, /example\.test|private|password|secret|Bearer|session|[\r\n]/)
  assert.equal(message.length, 1024)
})

await test('original error details bound circular cause chains and omit stacks and unknown thrown values', () => {
  const error = new Error('Connection failed')
  error.cause = error
  const details = originalErrorDetails(error)
  assert.deepEqual(details, {
    name: 'Error',
    message: 'Connection failed',
    cause: { name: 'Error', message: 'Connection failed', cause: { name: 'Error', message: 'Connection failed' } },
  })
  assert.equal(originalErrorDetails('private non-error value'), undefined)
})
