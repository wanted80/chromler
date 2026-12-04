import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, rename, rm, writeFile } from 'node:fs/promises'
import { createServer as httpServer, type Server } from 'node:http'
import { createServer as httpsServer } from 'node:https'
import { connect, type Socket } from 'node:net'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { parseRuntimeConfig } from '../runtime-config.ts'
import { createMetadataTransport, metadataRequest, readMetadataFile } from '../vpn-metadata-transport.ts'

async function listen(t: TestContext, server: Server, port = 0) {
  const sockets = new Set<Socket>()
  server.on('connection', (socket) => {
    sockets.add(socket)
    socket.on('close', () => sockets.delete(socket))
  })
  await new Promise<void>((resolve) => server.listen(port, '127.0.0.1', resolve))
  t.after(async () => {
    for (const socket of sockets) socket.destroy()
    await new Promise<void>((resolve) => server.close(() => resolve()))
  })
  const address = server.address()
  assert.ok(address && typeof address !== 'string')
  return address.port
}

await test('an HTTP verification failure between Docker probes clears the previous health streak', async (t) => {
  const runtime = await mkdtemp(join(tmpdir(), 'http-vpn-health-'))
  t.after(() => rm(runtime, { recursive: true, force: true }))
  const status = join(runtime, 'http-vpn-status')
  const sharedHealth = join(runtime, 'http-vpn-health')
  const stamp = join(sharedHealth, 'healthy-since')
  await mkdir(status)
  await mkdir(sharedHealth)
  await writeFile(
    join(status, 'applied.json'),
    JSON.stringify({ version: 2, provider: 'airvpn', identity: 'a'.repeat(64), countries: ['Sweden'] }),
  )
  const previous = Math.floor(Date.now() / 1000) - 120
  await writeFile(stamp, String(previous))
  let healthy = true
  await listen(
    t,
    httpServer((_, response) => response.writeHead(healthy ? 200 : 503).end()),
    9999,
  )
  await listen(
    t,
    httpServer((_, response) => response.end(JSON.stringify({ public_ip: '', country: '' }))),
    8000,
  )
  const config = parseRuntimeConfig(
    JSON.stringify({
      version: 1,
      vpns: {
        browser: { provider: 'airvpn', countries: ['Netherlands'] },
        http: { enabled: true, provider: 'airvpn', countries: ['Sweden'] },
      },
      chromler: {},
    }),
  )
  const transport = createMetadataTransport(config, true, runtime)
  assert.equal((await transport.observe('http')).healthySince, (previous + 1) * 1000)
  healthy = false
  assert.equal((await transport.observe('http')).healthy, false)
  await assert.rejects(readFile(stamp), { code: 'ENOENT' })
  healthy = true
  const next = await createMetadataTransport(config, true, runtime).observe('http')
  assert.equal(next.healthy, true)
  assert.equal(next.healthySince, undefined)
})

await test('HTTPS proxy resolves the destination, ignores bypass environment, and has no connection fallback', async (t) => {
  const proxy = httpServer()
  const connections: string[] = []
  proxy.on('connect', (request, socket) => {
    connections.push(request.url!)
    socket.end('HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n')
  })
  const port = await listen(t, proxy)
  const previous = process.env.NO_PROXY
  process.env.NO_PROXY = '*'
  t.after(() => {
    if (previous === undefined) delete process.env.NO_PROXY
    else process.env.NO_PROXY = previous
  })
  await assert.rejects(
    metadataRequest('https://unresolvable.invalid/json', AbortSignal.timeout(1000), 'http://127.0.0.1:' + port),
  )
  assert.deepEqual(connections, ['unresolvable.invalid:443'])
  await assert.rejects(
    metadataRequest('https://unresolvable.invalid/json', AbortSignal.timeout(1000), 'http://127.0.0.1:1'),
  )
  assert.equal(connections.length, 1)
})

await test('metadata failures leave an independent proxy transfer uninterrupted', async (t) => {
  const directory = await mkdtemp(join(tmpdir(), 'metadata-tls-'))
  t.after(() => rm(directory, { recursive: true, force: true }))
  const key = join(directory, 'key.pem'),
    certificate = join(directory, 'cert.pem')
  execFileSync(
    'openssl',
    [
      'req',
      '-x509',
      '-newkey',
      'rsa:2048',
      '-nodes',
      '-days',
      '1',
      '-keyout',
      key,
      '-out',
      certificate,
      '-subj',
      '/CN=fixture.invalid',
      '-addext',
      'subjectAltName=DNS:fixture.invalid',
    ],
    { stdio: 'ignore' },
  )
  const ca = await readFile(certificate, 'utf8')
  const origin = httpsServer({ key: await readFile(key), cert: ca }, (request, response) => {
    if (request.url === '/empty') {
      response.writeHead(204).end()
      return
    }
    if (request.url === '/metadata') {
      response.writeHead(503).end('unavailable')
      return
    }
    let sent = 0
    const timer = setInterval(() => {
      response.write('x'.repeat(1024))
      if (++sent === 20) {
        clearInterval(timer)
        response.end()
      }
    }, 5)
    response.on('close', () => clearInterval(timer))
  })
  const originPort = await listen(t, origin)
  const proxy = httpServer()
  const connections: string[] = []
  proxy.on('connect', (request, socket, head) => {
    connections.push(request.url!)
    const upstream = connect(originPort, '127.0.0.1', () => {
      socket.write('HTTP/1.1 200 Connection Established\r\n\r\n')
      if (head.length) upstream.write(head)
      socket.pipe(upstream)
      upstream.pipe(socket)
    })
    socket.on('error', () => upstream.destroy())
    upstream.on('error', () => socket.destroy())
    socket.on('close', () => upstream.destroy())
  })
  const proxyPort = await listen(t, proxy)
  const url = 'http://127.0.0.1:' + proxyPort
  const transfer = await metadataRequest('https://fixture.invalid/download', AbortSignal.timeout(2000), url, ca)
  const body = transfer.text()
  const failed = await metadataRequest('https://fixture.invalid/metadata', AbortSignal.timeout(2000), url, ca)
  assert.equal(failed.status, 503)
  await failed.body?.cancel()
  const empty = await metadataRequest('https://fixture.invalid/empty', AbortSignal.timeout(2000), url, ca)
  assert.equal(empty.status, 204)
  assert.equal(empty.body, null)
  assert.equal((await body).length, 20 * 1024)
  assert.deepEqual(connections, Array<string>(3).fill('fixture.invalid:443'))
})

await test('provider evidence distinguishes missing files, empty files and atomic replacements with the same IP', async (t) => {
  const directory = await mkdtemp(join(tmpdir(), 'metadata-files-'))
  t.after(() => rm(directory, { recursive: true, force: true }))
  const path = join(directory, 'ip')
  const absent = await readMetadataFile(path)
  await writeFile(path, '')
  const empty = await readMetadataFile(path)
  assert.notEqual(absent.version, empty.version)
  await writeFile(path, '192.0.2.1')
  const before = await readMetadataFile(path)
  await writeFile(path + '.next', before.text)
  await rename(path + '.next', path)
  const after = await readMetadataFile(path)
  assert.equal(before.text, after.text)
  assert.notEqual(before.version, after.version)
  await writeFile(path, 'x'.repeat(16385))
  await assert.rejects(readMetadataFile(path), /limit/)
})
