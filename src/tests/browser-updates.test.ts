import assert from 'node:assert/strict'
import { access, chmod, mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { tmpdir } from 'node:os'
import { crc32 } from 'node:zlib'
import { setTimeout as delay } from 'node:timers/promises'
import { test, type TestContext } from 'node:test'
import { BrowserUpdates, activationWindow } from '../browser-updates.ts'
import { updateDefaults } from '../operational-settings.ts'
import { WorkerError } from '../worker-policy.ts'

type Hooks = ConstructorParameters<typeof BrowserUpdates>[2]
const version = '154.0.1.2'
const platform = process.arch === 'arm64' ? 'linux-arm64' : 'linux64'
const archiveUrl = `https://storage.googleapis.com/chrome-for-testing-public/${version}/${platform}/chrome.zip`

// A valid stored ZIP with one harmless executable; no package downloads or fixture browser launches.
function archive(name = `chrome-${platform}/chrome`, mode = 0o100755): Buffer {
  const filename = Buffer.from(name)
  const data = Buffer.from('#!/bin/sh\nexit 0\n')
  const local = Buffer.alloc(30)
  local.writeUInt32LE(0x04034b50)
  local.writeUInt16LE(20, 4)
  local.writeUInt32LE(crc32(data), 14)
  local.writeUInt32LE(data.length, 18)
  local.writeUInt32LE(data.length, 22)
  local.writeUInt16LE(filename.length, 26)
  const central = Buffer.alloc(46)
  central.writeUInt32LE(0x02014b50)
  central.writeUInt16LE(0x0314, 4)
  central.writeUInt16LE(20, 6)
  central.writeUInt32LE(crc32(data), 16)
  central.writeUInt32LE(data.length, 20)
  central.writeUInt32LE(data.length, 24)
  central.writeUInt16LE(filename.length, 28)
  central.writeUInt32LE((mode << 16) >>> 0, 38)
  const end = Buffer.alloc(22)
  end.writeUInt32LE(0x06054b50)
  end.writeUInt16LE(1, 8)
  end.writeUInt16LE(1, 10)
  end.writeUInt32LE(central.length + filename.length, 12)
  end.writeUInt32LE(local.length + filename.length + data.length, 16)
  return Buffer.concat([local, filename, data, central, filename, end])
}

function downloads(t: TestContext, body = archive()) {
  const requests: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    requests.push(url)
    if (url === archiveUrl) return new Response(new Uint8Array(body))
    assert.equal(
      url,
      'https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json',
    )
    return Response.json({ channels: { Stable: { version, downloads: { chrome: [{ platform, url: archiveUrl }] } } } })
  })
  return requests
}

async function fixture(t: TestContext, overrides: Partial<Hooks> = {}) {
  const root = await mkdtemp(join(tmpdir(), 'browser-updates-'))
  t.after(() => rm(root, { recursive: true, force: true }))
  const image = join(root, 'image-chrome')
  await writeFile(image, 'fixture browser')
  let selected = image
  const calls: string[] = []
  const hooks: Hooks = {
    verify: async () => {
      calls.push('verify')
    },
    busy: () => false,
    recovering: () => false,
    maintenance: async (action, timeout, signal) => {
      assert.equal(timeout, updateDefaults.interruptionMs - updateDefaults.rollbackTimeoutMs)
      return action(signal)
    },
    compatibility: async (candidate) => {
      calls.push('check:' + candidate.version)
    },
    activate: async (candidate) => {
      calls.push('activate:' + candidate.version)
      selected = candidate.executablePath
    },
    ...overrides,
  }
  const updates = new BrowserUpdates({ ...updateDefaults, enabled: true }, image, hooks, root)
  await updates.load()
  t.after(() => updates.close())
  return { updates, image, root, calls, hooks, selected: () => selected }
}

await test('staging does not activate; activation and rollback persist their installation selection', async (t) => {
  const requests = downloads(t)
  const f = await fixture(t)
  const staged = await f.updates.update(true)
  assert.deepEqual(staged, f.updates.snapshot(), 'completed commands return the final idle state')
  assert.equal(f.updates.snapshot().active.executablePath, f.image)
  assert.equal(f.selected(), f.image)
  assert.equal(f.updates.snapshot().staged?.version, version)
  assert.deepEqual(f.calls, ['verify'])
  await f.updates.update(false, true)
  assert.equal(f.updates.snapshot().active.version, version)
  assert.equal(f.updates.snapshot().previous?.executablePath, f.image)
  assert.equal(requests.filter((url) => url === archiveUrl).length, 1, 'reuse the staged archive')
  const restarted = new BrowserUpdates({ ...updateDefaults, enabled: true }, f.image, f.hooks, f.root)
  await restarted.load()
  await restarted.rollback(true)
  assert.equal(f.selected(), f.image)
  assert.equal(restarted.snapshot().active.version, 'image')
  const manifest = JSON.parse(await readFile(join(f.root, 'manifest.json'), 'utf8')) as {
    active: { executablePath: string }
  }
  assert.equal(manifest.active.executablePath, f.image)
})

await test('incompatible candidates keep the working browser selected and staged for inspection', async (t) => {
  downloads(t)
  const f = await fixture(t, {
    compatibility: async () => {
      throw new Error('Fixture compatibility failure')
    },
  })
  await assert.rejects(
    f.updates.update(false, true),
    (error) => error instanceof WorkerError && error.code === 'BROWSER_UPDATE_FAILED',
  )
  assert.equal(f.selected(), f.image)
  assert.equal(f.updates.snapshot().active.version, 'image')
  assert.equal(f.updates.snapshot().staged?.version, version)
  assert.deepEqual(f.calls, ['verify', 'activate:image'])
})

await test('archive traversal and unavailable downloads cannot replace the working installation', async (t) => {
  downloads(t, archive('../outside'))
  const f = await fixture(t)
  await assert.rejects(f.updates.update(true), /working installation is retained/)
  assert.equal(f.updates.snapshot().staged, null)
  assert.equal(f.selected(), f.image)
})

await test('download-only cannot replace an image executable or its rollback alias', async (t) => {
  const f = await fixture(t)
  const requests = downloads(t)
  const folder = join(f.root, 'installations', version, `chrome-${platform}`)
  const binary = join(folder, 'chrome')
  await mkdir(folder, { recursive: true })
  await writeFile(binary, 'original')
  const link = join(f.root, 'custom-chrome')
  await symlink(binary, link)
  for (const path of [binary, link]) {
    const updates = new BrowserUpdates(updateDefaults, path, f.hooks, f.root)
    await assert.rejects(updates.load(), /managed browser directory/)
  }
  assert.equal(requests.length, 0)
  await rm(f.image)
  await symlink(binary, f.image)
  await assert.rejects(f.updates.update(true), { code: 'BROWSER_UPDATE_FAILED' })
  assert.equal(await readFile(binary, 'utf8'), 'original')
  assert.equal(f.updates.snapshot().staged, null)
  assert.deepEqual(f.calls, ['verify'])
})

await test('invalid archives never publish and a corrected download repairs a stale version directory', async (t) => {
  const f = await fixture(t)
  const directory = join(f.root, 'installations', version)
  for (const invalid of [archive('wrong-path'), archive(undefined, 0o100644)]) {
    downloads(t, invalid)
    await assert.rejects(f.updates.update(true), { code: 'BROWSER_UPDATE_FAILED' })
    assert.equal(f.updates.snapshot().staged, null)
    await assert.rejects(access(directory), { code: 'ENOENT' })
  }
  await mkdir(directory, { recursive: true })
  await writeFile(join(directory, 'orphan'), 'incomplete')
  const restarted = new BrowserUpdates(updateDefaults, f.image, f.hooks, f.root)
  await restarted.load()
  const requests = downloads(t)
  await restarted.update(true)
  const binary = join(directory, `chrome-${platform}`, 'chrome')
  assert.equal(restarted.snapshot().staged?.executablePath, binary)
  await chmod(binary, 0o600)
  await restarted.update(true)
  assert.equal(requests.filter((url) => url === archiveUrl).length, 2)
  assert.equal(restarted.executablePath, f.image)
})

await test('successful download responses can set a cooldown without losing the staged browser', async (t) => {
  const requests = downloads(t)
  const get = globalThis.fetch
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    const response = await get(url)
    response.headers.set('Retry-After', '60')
    return response
  })
  const f = await fixture(t)
  await f.updates.update(true)
  assert.equal(f.updates.snapshot().staged?.version, version)
  await assert.rejects(f.updates.update(true), { code: 'SITE_COOLDOWN' })
  assert.equal(requests.length, 2)
})

await test('download Retry-After persists across restart and does not allow a second request', async (t) => {
  let requests = 0
  t.mock.method(globalThis, 'fetch', async () => {
    requests++
    return new Response('Fixture limit', { status: 429, headers: { 'Retry-After': '3600' } })
  })
  const f = await fixture(t)
  await assert.rejects(
    f.updates.update(true),
    (error) => error instanceof WorkerError && error.retryAfterMs === 3600000,
  )
  const restarted = new BrowserUpdates({ ...updateDefaults, enabled: true }, f.image, f.hooks, f.root)
  await restarted.load()
  await assert.rejects(
    restarted.update(true),
    (error) => error instanceof WorkerError && error.code === 'SITE_COOLDOWN' && error.retryAfterMs! > 3500000,
  )
  assert.equal(requests, 1)
  assert.equal(f.selected(), f.image)
})

await test('an unfollowed download redirect preserves Retry-After for the source origin', async (t) => {
  const fetch = t.mock.method(globalThis, 'fetch', async () => {
    return new Response(null, { status: 302, headers: { Location: '/later.json', 'Retry-After': '120' } })
  })
  const f = await fixture(t)
  await assert.rejects(f.updates.update(true), { code: 'BROWSER_DOWNLOAD_FAILED', retryAfterMs: 120000 })
  const restarted = new BrowserUpdates({ ...updateDefaults, enabled: true }, f.image, f.hooks, f.root)
  await restarted.load()
  await assert.rejects(restarted.update(true), { code: 'SITE_COOLDOWN' })
  assert.equal(fetch.mock.callCount(), 1)
  assert.equal(fetch.mock.calls[0].arguments[1]?.redirect, 'manual')
})

await test('VPN recovery interrupts compatibility checking and waits for rollback cleanup', async (t) => {
  downloads(t)
  let started!: () => void
  const checking = new Promise<void>((resolve) => {
    started = resolve
  })
  const f = await fixture(t, {
    compatibility: async (_candidate, signal) => {
      started()
      await delay(10000, undefined, { signal })
    },
  })
  const update = f.updates.update(false, true)
  const interrupted = assert.rejects(update, (error) => error instanceof WorkerError && error.code === 'VPN_RECOVERING')
  await checking
  await f.updates.interrupt()
  await interrupted
  assert.equal(f.selected(), f.image)
  assert.equal(f.updates.snapshot().phase, 'idle')
  assert.equal(f.calls.at(-1), 'activate:image')
})

await test('activation windows respect local time, boundaries, timezone changes and weekends', () => {
  assert.equal(activationWindow(updateDefaults, new Date('2026-10-15T04:59:59Z')), null)
  assert.equal(activationWindow(updateDefaults, new Date('2026-10-15T05:00:00Z')), '2026-10-15')
  assert.equal(activationWindow(updateDefaults, new Date('2026-10-15T05:14:59Z')), '2026-10-15')
  assert.equal(activationWindow(updateDefaults, new Date('2026-10-15T05:15:00Z')), null)
  assert.equal(activationWindow({ ...updateDefaults, timezone: 'UTC' }, new Date('2026-10-15T05:00:00Z')), null)
  assert.equal(activationWindow({ ...updateDefaults, weekday: 6 }, new Date('2026-10-17T05:00:00Z')), null)
  assert.equal(activationWindow(updateDefaults, new Date('2026-10-29T06:00:00Z')), '2026-10-29')
})

await test('a failed manifest commit rolls back the selected browser and persists the prior installation', async (t) => {
  downloads(t)
  let root = ''
  let selected = 'image'
  const f = await fixture(t, {
    activate: async (candidate) => {
      selected = candidate.version
      // Deny the candidate manifest commit; rollback can repair the directory and save the prior state.
      await chmod(root, candidate.version === 'image' ? 0o700 : 0o500)
    },
  })
  root = f.root
  try {
    await assert.rejects(f.updates.update(false, true), /working installation is retained/)
    assert.equal(selected, 'image')
    assert.equal(f.updates.snapshot().active.version, 'image')
    const restarted = new BrowserUpdates({ ...updateDefaults, enabled: true }, f.image, f.hooks, f.root)
    await restarted.load()
    assert.equal(restarted.executablePath, f.image)
    assert.equal(restarted.snapshot().staged?.version, version)
  } finally {
    await chmod(root, 0o700)
  }
})

await test('unsupported platforms and interrupted downloads leave no partial stage or changed selection', async (t) => {
  const f = await fixture(t)
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json({ channels: { Stable: { version, downloads: { chrome: [] } } } }),
  )
  await assert.rejects(
    f.updates.update(true),
    (error) => error instanceof WorkerError && error.code === 'BROWSER_UNSUPPORTED',
  )
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    if (url !== archiveUrl)
      return Response.json({
        channels: { Stable: { version, downloads: { chrome: [{ platform, url: archiveUrl }] } } },
      })
    return new Response(
      new ReadableStream({
        start(controller) {
          controller.error(new Error('Fixture interrupted archive'))
        },
      }),
    )
  })
  await assert.rejects(f.updates.update(true), /working installation is retained/)
  assert.equal(f.selected(), f.image)
  assert.equal(f.updates.snapshot().staged, null)
  await assert.rejects(access(join(f.root, 'staging')), { code: 'ENOENT' })
})

await test('image slots follow a new configured executable across a restart and rollback', async (t) => {
  downloads(t)
  const f = await fixture(t)
  await f.updates.update(true)
  const replacement = join(f.root, 'replacement')
  await writeFile(replacement, 'fixture')
  const restarted = new BrowserUpdates(updateDefaults, replacement, f.hooks, f.root)
  await restarted.load()
  assert.equal(restarted.executablePath, replacement)
  await restarted.update(false, true)
  const again = new BrowserUpdates(updateDefaults, f.image, f.hooks, f.root)
  await again.load()
  await again.load()
  await again.rollback(true)
  assert.equal(again.executablePath, f.image)
})
