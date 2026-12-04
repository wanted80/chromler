import { copyFileSync, mkdirSync } from 'node:fs'
import { dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

const assetCopies = [
  {
    from: new URL('../src/browser-profiles/presets.json', import.meta.url),
    to: new URL('../build/browser-profiles/presets.json', import.meta.url),
  },
]

for (const asset of assetCopies) {
  mkdirSync(dirname(fileURLToPath(asset.to)), { recursive: true })
  copyFileSync(asset.from, asset.to)
}

console.log(`Copied ${assetCopies.length} browser profile asset file.`)
