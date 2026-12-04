// Run only with Docker --network none. Every URL is a loopback fixture.
import { createServer } from 'node:http'
import { readFileSync } from 'node:fs'
import { createChromlerSession } from '../build/chromler.js'
import { getBrowserProfileCountry } from '../build/browser-profiles/countries.js'
import { createWorker } from '../build/worker.js'
import { crawlFixture as crawl, createWorkerFixtureSession } from '../build/tests/worker-fixture.js'

const iterations = 5
const fixture = createServer((_request, response) => {
  response.setHeader('Content-Type', 'text/html')
  response.end(`<!doctype html><title>Local benchmark</title><main>${'<p>Fixture catalog item</p>'.repeat(500)}</main>`)
})
await new Promise((resolve) => fixture.listen(0, '127.0.0.1', resolve))
const url = `http://127.0.0.1:${fixture.address().port}/`
const options = { fingerprintProfileId: 'native', retries: 0 }
function memoryMiB() {
  try {
    const current = Number(readFileSync('/sys/fs/cgroup/memory.current', 'utf8'))
    const inactive = Number(
      readFileSync('/sys/fs/cgroup/memory.stat', 'utf8').match(/^inactive_file (\d+)$/m)?.[1] || 0,
    )
    return Math.round((current - inactive) / 1024 / 1024)
  } catch {
    return null
  }
}
async function measure(name, run) {
  const times = []
  let peak = memoryMiB() || 0
  const sampler = setInterval(() => {
    peak = Math.max(peak, memoryMiB() || 0)
  }, 25)
  try {
    for (let index = 0; index < iterations; index += 1) {
      const start = performance.now()
      await run()
      times.push(Math.round(performance.now() - start))
    }
  } finally {
    clearInterval(sampler)
  }
  const sorted = times.toSorted((a, b) => a - b)
  console.log(
    JSON.stringify({
      name,
      iterations,
      timesMs: times,
      medianMs: sorted[Math.floor(sorted.length / 2)],
      maxMs: sorted.at(-1),
      sampledPeakWorkingSetMiB: peak,
    }),
  )
}
try {
  await measure('fresh browser per URL, existing container', () => crawl(url, options))
  const session = await createChromlerSession(options)
  try {
    await measure('reused browser session', () => session.crawl(url))
  } finally {
    await session.close()
  }
  const worker = await createWorker({
    checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands') }),
    minIntervalMs: 0,
    createSession: () =>
      createWorkerFixtureSession(new Map([['https://fixture.example', new URL(url).origin]]), options),
  })
  try {
    await new Promise((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const endpoint = `http://127.0.0.1:${worker.server.address().port}`
    await measure('reused browser, local HTTP API', async () => {
      const response = await fetch(`${endpoint}/crawl`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url: 'https://fixture.example/', allowedOrigins: ['https://fixture.example'] }),
      })
      if (!response.ok) throw new Error(`Benchmark request failed: ${response.status}`)
      await response.text()
    })
    const stats = await fetch(`${endpoint}/status`)
    const data = await stats.json()
    console.log(
      JSON.stringify({
        name: 'worker after five jobs',
        browserStarts: data.browserStarts,
        completed: data.completed,
        idleWorkingSetMiB: memoryMiB(),
      }),
    )
  } finally {
    await worker.close()
  }
} finally {
  fixture.closeAllConnections()
  await new Promise((resolve) => fixture.close(resolve))
}
