import { readFile, writeFile } from 'node:fs/promises'
import { configurationSchema } from '../build/config-schema.js'

const banner =
  '// Authoritative service reference for development and standalone deployment.\n// For a new source checkout, copy this to config.jsonc and choose providers and countries.\n// For an installed deployment, add selected settings to your existing config.jsonc.\n// .env selects Docker images, mounts, localhost ports, Compose profiles and container TZ.\n// Validate with chromler validate or node build/runtime-config.js config.jsonc.\n// See docs/configuration.md for apply procedures. Keep credentials in runtime secret files.\n// Fixed VPN safeguards: IPv4 full tunnel, firewall on, VPN-local DNS, native recovery,\n// private control/health endpoints, proxy request logging off, no Docker socket or direct fallback.\n'
function comments(text, indent) {
  const lines = []
  let line = ''
  for (const word of text.split(/\s+/)) {
    if ((line + ' ' + word).trim().length > 106 - indent.length) {
      lines.push(indent + '// ' + line)
      line = word
    } else line = (line + ' ' + word).trim()
  }
  if (line) lines.push(indent + '// ' + line)
  return lines.join('\n')
}
function render(schema, level = 0) {
  const indent = '  '.repeat(level)
  const output = ['{']
  for (const [key, child] of Object.entries(schema.properties)) {
    const space = indent + '  '
    output.push(comments(child.description, space))
    if (child.type === 'object') {
      output.push(space + JSON.stringify(key) + ': ' + render(child, level + 1) + ',')
    } else {
      if (child.default === undefined) {
        const example = key === 'locale' ? 'en-GB' : 'Europe/Amsterdam'
        output.push(space + '// ' + JSON.stringify(key) + ': ' + JSON.stringify(example) + ',')
      } else output.push(space + JSON.stringify(key) + ': ' + JSON.stringify(child.default) + ',')
    }
  }
  output.push(indent + '}')
  return output.join('\n')
}
const artifacts = {
  'config.schema.json': JSON.stringify(configurationSchema, null, 4) + '\n',
  'config.example.jsonc': banner + render(configurationSchema) + '\n',
}
for (const [path, content] of Object.entries(artifacts)) {
  if (process.argv.includes('--check')) {
    if ((await readFile(path, 'utf8')) !== content) throw new Error(path + ' is out of date; run pnpm config:reference')
  } else await writeFile(path, content)
}
