import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { parseRuntimeConfig } from '../build/runtime-config.js'

await test('the operator guide minimal configuration is valid and uses the documented defaults', () => {
  const guide = readFileSync('docs/deployment.md', 'utf8')
  const blocks = [...guide.matchAll(/```json\n([\s\S]*?)\n```/g)].map((match) => JSON.parse(match[1]))
  const config = parseRuntimeConfig(JSON.stringify(blocks.find((block) => block.version === 1)))
  assert.deepEqual(config.vpns.browser.countries, ['Netherlands'])
  assert.deepEqual(config.vpns.http.countries, ['Sweden'])
  assert.equal(config.vpns.http.enabled, false)
  assert.equal(config.debug.enabled, false)
  assert.equal(config.chromler.vpnRotation.enabled, false)
  assert.equal(config.chromler.browserUpdates.enabled, true)
  assert.equal(config.chromler.browserUpdates.automatic, true)
  assert.equal(config.chromler.crawlDeadlineMs, 420000)
  assert.equal(config.chromler.vpnRotation.originFailureCooldownMs, 86400000)
})
