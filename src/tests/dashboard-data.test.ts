import assert from 'node:assert/strict'
import { createServer } from 'node:http'
import { test } from 'node:test'
import { readTerminalStatus } from '../dashboard-data.ts'

await test('terminal status only reads loopback status, refuses redirects and bounds response size', async () => {
  const seen: string[] = []
  let mode = 'ok'
  const server = createServer((request, response) => {
    seen.push(request.url ?? '')
    if (mode === 'redirect') response.writeHead(302, { Location: 'https://must-not-contact.example' }).end()
    else if (mode === 'large') response.end(' '.repeat(1024 * 1024 + 1))
    else if (mode === 'invalid') response.end('invalid json')
    else response.end(JSON.stringify({ ready: true }))
  })
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  try {
    const address = server.address()
    assert.ok(address && typeof address !== 'string')
    assert.deepEqual(await readTerminalStatus(address.port), { ready: true })
    for (mode of ['redirect', 'large', 'invalid']) await assert.rejects(readTerminalStatus(address.port))
    assert.deepEqual(seen, ['/status', '/status', '/status', '/status'])
  } finally {
    server.closeAllConnections()
    await new Promise<void>((resolve) => server.close(() => resolve()))
  }
})
