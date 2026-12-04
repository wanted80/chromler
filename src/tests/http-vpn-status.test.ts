import assert from 'node:assert/strict'
import { createServer, request as httpRequest, type Server } from 'node:http'
import { test, type TestContext } from 'node:test'
import { createHttpVpnStatusServer, httpVpnCountry, localRead } from '../http-vpn-status.ts'
import { createWorker } from '../worker.ts'
import { WorkerError } from '../worker-policy.ts'

const IP = '192.0.2.1'
const STATUS = { healthy: true as const, exitIp: IP, country: 'Canada', countryCode: 'ca' }

async function listen(t: TestContext, server: Server, port = 0) {
  await new Promise<void>((resolve) => server.listen(port, '127.0.0.1', resolve))
  t.after(async () => {
    server.closeAllConnections()
    if (server.listening) await new Promise<void>((resolve) => server.close(() => resolve()))
  })
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  return 'http://127.0.0.1:' + address.port
}

await test('local VPN reads reject redirects, invalid or oversized JSON and stalled responses', async (t) => {
  let status = 200
  let body = '{"public_ip":"192.0.2.1","country":"Canada"}'
  let stall = false
  const endpoint = new URL(
    await listen(
      t,
      createServer((_request, response) => {
        if (!stall) response.writeHead(status).end(body)
      }),
    ),
  )
  const read = () => localRead(endpoint.hostname, Number(endpoint.port), '/v1/publicip/ip', 100)
  assert.deepEqual(await read(), { public_ip: IP, country: 'Canada' })
  for (const invalid of [302, 401, 503]) {
    status = invalid
    await assert.rejects(read())
  }
  status = 200
  for (const invalid of ['{bad', 'x'.repeat(4097)]) {
    body = invalid
    await assert.rejects(read())
  }
  stall = true
  const started = performance.now()
  await assert.rejects(read())
  assert.ok(performance.now() - started < 1000)
})

await test('country names and codes retain browser conventions without browser profile restrictions', () => {
  for (const [input, name, code] of [
    [' SE ', 'Sweden', 'se'],
    ['Czechia', 'Czech Republic', 'cz'],
    ['Canada', 'Canada', 'ca'],
    ['United States of America', 'United States', 'us'],
    ['Japan', 'Japan', 'jp'],
    ['New Zealand', 'New Zealand', 'nz'],
  ])
    assert.deepEqual(httpVpnCountry(input), { name, code })
  assert.equal(httpVpnCountry('Unknown Region'), undefined)
  assert.equal(httpVpnCountry('not a country'), undefined)
})

function localRequest(url: string, headers: Record<string, string | undefined> = {}) {
  return new Promise<{
    status: number
    body: { error: { code: string; retryAfterMs: number | null } }
    retryAfter?: string
  }>((resolve, reject) => {
    const call = httpRequest(url, { headers }, (response) => {
      const chunks: Buffer[] = []
      response.on('data', (chunk: Buffer) => chunks.push(chunk))
      response.on('error', reject)
      response.on('end', () =>
        resolve({
          status: response.statusCode!,
          body: JSON.parse(Buffer.concat(chunks).toString()) as {
            error: { code: string; retryAfterMs: number | null }
          },
          retryAfter: response.headers['retry-after'],
        }),
      )
    })
    call.on('error', reject)
    call.end()
  })
}

await test('HTTP status uses the browser error envelope, local access rules and Retry-After behavior', async (t) => {
  let calls = 0
  const endpoint = await listen(
    t,
    createHttpVpnStatusServer(async () => {
      calls++
      throw new WorkerError('VPN_UNAVAILABLE', 'HTTP VPN unavailable', 503, 1501)
    }),
  )
  const error = await localRequest(endpoint + '/status')
  assert.equal(error.status, 503)
  assert.equal(error.retryAfter, '2')
  assert.deepEqual(error.body, {
    error: { code: 'VPN_UNAVAILABLE', message: 'HTTP VPN unavailable', retryAfterMs: 1501 },
  })
  for (const headers of [
    { Origin: 'http://localhost' },
    { Host: 'outside.example' },
    { 'Sec-Fetch-Site': 'cross-site' },
  ]) {
    const response = await localRequest(endpoint + '/status', headers)
    assert.equal(response.status, 403)
    assert.equal(response.body.error.code, 'LOCAL_CLIENT_REQUIRED')
  }
  for (const path of ['/debug/snapshot', '/api/snapshot', '/status?target=other']) {
    const response = await localRequest(endpoint + path)
    assert.equal(response.status, 404)
    assert.equal(response.body.error.code, 'NOT_FOUND')
  }
  assert.equal(calls, 1)
  const unexpected = await listen(
    t,
    createHttpVpnStatusServer(() => {
      throw new Error('private error')
    }),
  )
  const sanitized = await localRequest(unexpected + '/status')
  assert.equal(sanitized.status, 503)
  assert.deepEqual(sanitized.body, {
    error: { code: 'VPN_UNAVAILABLE', message: 'HTTP VPN status unavailable', retryAfterMs: null },
  })
})

await test('one worker serves both listeners without changing browser status or requiring debug', async (t) => {
  const worker = await createWorker({
    checkVpn: async () => {
      throw new WorkerError('VPN_UNAVAILABLE', 'Browser unavailable')
    },
    httpStatus: async () => STATUS,
  })
  t.after(() => worker.close())
  assert.ok(worker.httpStatusServer)
  const browser = await listen(t, worker.server)
  const http = await listen(t, worker.httpStatusServer)
  const browserResponse = await fetch(browser + '/status')
  assert.equal(browserResponse.status, 200)
  const browserStatus = (await browserResponse.json()) as { ready: boolean; readinessError: string }
  assert.equal(browserStatus.ready, false)
  assert.equal(browserStatus.readinessError, 'VPN_UNAVAILABLE')
  const health = await fetch(browser + '/healthz')
  assert.equal(health.status, 503)
  assert.deepEqual(await health.json(), {
    error: { code: 'VPN_UNAVAILABLE', message: 'Browser unavailable', retryAfterMs: null },
  })
  assert.deepEqual(await (await fetch(http + '/status')).json(), STATUS)
  await worker.close()
  assert.equal(worker.server.listening, false)
  assert.equal(worker.httpStatusServer.listening, false)
})
