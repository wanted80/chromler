import { loadRuntimeConfig } from './runtime-config.ts'
import { createMetadataTransport } from './vpn-metadata-transport.ts'
import { VpnMetadataCoordinator } from './vpn-metadata.ts'
import { WorkerError } from './worker-policy.ts'

async function main() {
  const [wait] = process.argv.slice(2)
  if (process.argv.length !== 3 || !/^--wait-ms=\d+$/.test(wait ?? '')) throw new Error('Expected --wait-ms')
  const config = await loadRuntimeConfig()
  const limit = config.chromler.http.controlTimeoutMs
  const metadata = new VpnMetadataCoordinator({
    ...createMetadataTransport(config, true),
    path: config.chromler.statePath,
    timing: config.chromler.vpnMetadata,
    verification: config.chromler.exitVerification,
  })
  try {
    const result = await metadata.checkWithWait(
      'http',
      Math.min(Number(wait.slice(10)), limit),
      AbortSignal.timeout(limit),
    )
    console.log(JSON.stringify(result, null, 2))
  } finally {
    await metadata.close()
  }
}

await main().catch((error: unknown) => {
  const details =
    error instanceof WorkerError
      ? { code: error.code, message: error.message, retryAfterMs: error.retryAfterMs }
      : { code: 'VPN_UNAVAILABLE', message: 'HTTP VPN verification failed', retryAfterMs: null }
  console.log(JSON.stringify({ error: details }, null, 2))
  process.exitCode = 1
})
