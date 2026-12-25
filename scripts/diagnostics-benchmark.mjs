// Offline loopback-only benchmark. Run in Docker --network none, with --expose-gc.
import { createServer } from 'node:http'
import { readFileSync } from 'node:fs'
import { setTimeout as delay } from 'node:timers/promises'
import { getBrowserProfileCountry } from '../build/browser-profiles/countries.js'
import { createWorker } from '../build/worker.js'
import { createWorkerFixtureSession } from '../build/tests/worker-fixture.js'

function usage() {
  const memory = Number(readFileSync('/sys/fs/cgroup/memory.current', 'utf8'))
  const cpu = Number(readFileSync('/sys/fs/cgroup/cpu.stat', 'utf8').match(/usage_usec (\d+)/)[1])
  return {
    memoryMiB: Math.round(memory / 1048576),
    cpuMs: cpu / 1000,
    heapKiB: Math.round(process.memoryUsage().heapUsed / 1024),
  }
}
const fixture = createServer((request, response) => {
  response.setHeader('Content-Type', 'text/html')
  response.end(
    '<!doctype html><main>' +
      '<p>Local fixture</p>'.repeat(500) +
      '</main><script>for(let i=0;i<10;i++)fetch("/resource").catch(()=>{})</script>',
  )
})
await new Promise((resolve) => fixture.listen(0, '127.0.0.1', resolve))
const url = 'http://127.0.0.1:' + fixture.address().port
try {
  for (const viewing of [false, true, false]) {
    const worker = await createWorker({
      checkVpn: async () => ({ ip: '192.0.2.1', country: getBrowserProfileCountry('Netherlands') }),
      minIntervalMs: 0,
      diagnostics: { enabled: true, pollIntervalMs: 1000 },
      createSession: (_profile, diagnostics) =>
        createWorkerFixtureSession(new Map([['https://fixture.example', url]]), { diagnostics }),
    })
    await new Promise((resolve) => worker.server.listen(0, '127.0.0.1', resolve))
    const endpoint = 'http://127.0.0.1:' + worker.server.address().port
    let polling,
      requests = 0
    const poll = async () => {
      const response = await fetch(endpoint + '/debug/snapshot')
      await response.text()
      requests++
    }
    if (viewing) {
      await poll()
      polling = setInterval(() => {
        poll().catch((error) => {
          clearInterval(polling)
          console.error(error)
          process.exitCode = 1
        })
      }, 1000)
    }
    const before = usage(),
      times = []
    let peak = before.memoryMiB
    const sampler = setInterval(() => {
      peak = Math.max(peak, usage().memoryMiB)
    }, 25)
    try {
      for (let i = 0; i < 7; i++) {
        const start = performance.now()
        const response = await fetch(endpoint + '/crawl', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ url: 'https://fixture.example/', allowedOrigins: ['https://fixture.example'] }),
        })
        if (!response.ok) throw new Error('Fixture failed ' + response.status)
        await response.text()
        times.push(Math.round(performance.now() - start))
      }
    } finally {
      clearInterval(polling)
      clearInterval(sampler)
    }
    const after = usage()
    await delay(3200)
    global.gc?.()
    console.log(
      JSON.stringify({
        viewing,
        timesMs: times,
        medianMs: times.toSorted((a, b) => a - b)[3],
        cpuMs: Math.round(after.cpuMs - before.cpuMs),
        peakContainerMiB: peak,
        diagnosticRequests: requests,
        afterExpiry: usage(),
      }),
    )
    await worker.close()
  }
} finally {
  fixture.closeAllConnections()
  await new Promise((resolve) => fixture.close(resolve))
}
