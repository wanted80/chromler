import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { lstat, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { request } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { createOperatorServer } from '../operator.ts'

async function socketPath(t: TestContext) {
  const root = await mkdtemp(join(tmpdir(), 'operator-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  return join(root, 'worker.sock')
}
function command(path: string, body = '{"command":"status"}', method = 'POST', route = '/control') {
  return new Promise<{ status: number; body: string }>((resolve, reject) => {
    const call = request({ socketPath: path, path: route, method, signal: AbortSignal.timeout(2000) }, (response) => {
      const chunks: Buffer[] = []
      response.on('data', (chunk: Buffer) => chunks.push(chunk))
      response.on('end', () => resolve({ status: response.statusCode!, body: Buffer.concat(chunks).toString() }))
      response.on('error', reject)
    })
    call.on('error', reject)
    call.end(body)
  })
}

await test('only one coordinator owns the private socket and close removes it', async (t) => {
  const path = await socketPath(t)
  const server = await createOperatorServer(path, 1000, async () => ({ ready: true }))
  t.after(() => server.close())
  assert.equal((await lstat(path)).mode & 0o777, 0o600)
  assert.equal((await command(path)).status, 200)
  await assert.rejects(
    createOperatorServer(path, 1000, async () => ({})),
    /Another worker/,
  )
  assert.equal((await command(path)).body, '{"ready":true}')
  await server.close()
  await assert.rejects(lstat(path), { code: 'ENOENT' })
})

await test('regular files, symlinks and foreign ownership cannot be replaced by a control socket', async (t) => {
  const path = await socketPath(t)
  await writeFile(path, 'preserve')
  await assert.rejects(
    createOperatorServer(path, 1000, async () => ({})),
    /not owned/,
  )
  assert.equal(await readFile(path, 'utf8'), 'preserve')
  await rm(path)
  await symlink(path + '.target', path)
  await assert.rejects(
    createOperatorServer(path, 1000, async () => ({})),
    /not owned/,
  )
  assert.equal((await lstat(path)).isSymbolicLink(), true)
  await rm(path)
  t.mock.method(process as NodeJS.Process & { getuid: () => number }, 'getuid', () => 12345)
  await assert.rejects(
    createOperatorServer(path, 1000, async () => ({})),
    /directory is not owned/,
  )
})

await test('an owned socket from a crashed process is recovered', async (t) => {
  const path = await socketPath(t)
  const child = spawn(
    process.execPath,
    [
      '--input-type=module',
      '-e',
      'import { createServer } from "node:net"; createServer().listen(process.argv[1], () => process.stdout.write("ready"));',
      path,
    ],
    { stdio: ['ignore', 'pipe', 'inherit'] },
  )
  t.after(() => {
    child.kill('SIGKILL')
  })
  await once(child.stdout, 'data')
  child.kill('SIGKILL')
  await once(child, 'exit')
  assert.equal((await lstat(path)).isSocket(), true)
  const server = await createOperatorServer(path, 1000, async () => ({ ready: true }))
  t.after(() => server.close())
  assert.equal((await command(path)).status, 200)
})

await test('invalid command data never reaches the coordinator', async (t) => {
  const path = await socketPath(t)
  let calls = 0
  const server = await createOperatorServer(path, 1000, async () => {
    calls++
    return {}
  })
  t.after(() => server.close())
  for (const body of [
    '{',
    'null',
    '[]',
    '{"command":"invalid"}',
    '{"command":"update","outsideWindow":"true"}',
    '{"command":"status","unknown":1}',
    '{"command":"creepjs","authorizedOrigins":["http://localhost"]}',
  ]) {
    assert.equal((await command(path, body)).status, 400, body)
  }
  assert.equal((await command(path, '', 'GET')).status, 404)
  assert.equal((await command(path, '{}', 'POST', '/other')).status, 404)
  assert.equal(calls, 0)
})

await test('command execution has a deadline and receives cancellation before cleanup', async (t) => {
  const path = await socketPath(t)
  let cancelled = false
  const server = await createOperatorServer(path, 30, async (_command, signal) => {
    try {
      await delay(1000, undefined, { signal })
    } finally {
      cancelled = signal.aborted
    }
  })
  t.after(() => server.close())
  const response = await command(path)
  assert.equal(response.status, 504)
  assert.match(response.body, /OPERATOR_TIMEOUT/)
  assert.equal(cancelled, true)
})

await test('check-vpn accepts only a known role and bounded wait, then dispatches through the owner socket', async (t) => {
  const path = await socketPath(t)
  const commands: unknown[] = []
  const server = await createOperatorServer(path, 1000, async (input) => {
    commands.push(input)
    return { healthy: true }
  })
  t.after(() => server.close())
  for (const role of ['browser', 'http']) {
    const input = { command: 'check-vpn', role, waitMs: 999 }
    assert.equal((await command(path, JSON.stringify(input))).status, 200)
    assert.deepEqual(commands.at(-1), input)
  }
  for (const invalid of [{ role: 'unknown' }, { waitMs: -1 }, { waitMs: 1001 }, { waitMs: '100' }])
    assert.equal((await command(path, JSON.stringify({ command: 'check-vpn', ...invalid }))).status, 400)
  assert.equal(commands.length, 2)
})
