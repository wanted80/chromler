import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { mkdtemp, rm, symlink } from 'node:fs/promises'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join, resolve as resolvePath } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test } from 'node:test'

import { startFixtureWorker } from './worker-fixture.ts'
import { DEFAULT_BROWSER_FINGERPRINT_PROFILES, crawl, getBrowserWebGlProfile, getCliVersion } from '../chromler.ts'

const projectRoot = fileURLToPath(new URL('../../', import.meta.url))
const CLI_TIMEOUT_MS = 120000

type ChromlerCommandResult = {
  code: number | null
  signal: NodeJS.Signals | null
  stderr: string
  stdout: string
}

type BrowserDiagnostics = {
  navigatorOwnProperties: string[]
  screenOwnProperties: string[]
  outerWidthGetter: string
  platform: string
  pluginsLength: number
  pluginsType: string
  webdriverInNavigator: boolean
  webdriverInNavigatorPrototype: boolean
  webdriverValue: boolean
  webglRenderer: string | null
  webglVendor: string | null
  webglVendorBeforeExtension: string | null
  webglRejectsInvalidReceiver: boolean
  windowChromeType: string
}

type WorkerAndScreenDiagnostics = {
  deviceHeight: number
  deviceWidth: number
  innerHeight: number
  innerWidth: number
  platform: string
  screenHeight: number
  screenWidth: number
  worker: {
    languages: string[]
    platform: string
    ua: string
    uaDataPlatform: string | null
    webglRenderer: string | null
    webglVendor: string | null
  }
}

function escapeForRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

function extractBrowserDiagnostics(html: string): BrowserDiagnostics {
  const diagnosticsMatch = html.match(/<pre id="diagnostics">([^<]+)<\/pre>/)

  assert.ok(diagnosticsMatch, 'Expected the crawled HTML to contain browser diagnostics')
  return JSON.parse(diagnosticsMatch[1]) as BrowserDiagnostics
}

function extractWorkerAndScreenDiagnostics(html: string): WorkerAndScreenDiagnostics {
  const diagnosticsMatch = html.match(/<pre id="worker-screen-diagnostics">([^<]+)<\/pre>/)

  assert.ok(diagnosticsMatch, 'Expected the crawled HTML to contain worker and screen diagnostics')
  return JSON.parse(diagnosticsMatch[1]) as WorkerAndScreenDiagnostics
}

function matchesCuratedWebGlFingerprint(diagnostics: BrowserDiagnostics): boolean {
  return DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => {
    const webglProfile = getBrowserWebGlProfile(profile)

    return (
      profile.navigator.platform === diagnostics.platform &&
      webglProfile.vendor === diagnostics.webglVendor &&
      webglProfile.renderer === diagnostics.webglRenderer
    )
  })
}

function matchesCuratedWorkerWebGlFingerprint(diagnostics: WorkerAndScreenDiagnostics): boolean {
  return DEFAULT_BROWSER_FINGERPRINT_PROFILES.some((profile) => {
    const webglProfile = getBrowserWebGlProfile(profile)

    return (
      profile.navigator.platform === diagnostics.worker.platform &&
      webglProfile.vendor === diagnostics.worker.webglVendor &&
      webglProfile.renderer === diagnostics.worker.webglRenderer
    )
  })
}

async function runCommand(command: string, args: string[], port?: string): Promise<ChromlerCommandResult> {
  return new Promise<ChromlerCommandResult>((resolve, reject) => {
    const childProcess = spawn(command, args, {
      cwd: projectRoot,
      env: port ? { ...process.env, CHROMLER_API_PORT: port } : process.env,
      stdio: ['ignore', 'pipe', 'pipe'],
    })

    let stdout = ''
    let stderr = ''

    childProcess.stdout.setEncoding('utf8')
    childProcess.stderr.setEncoding('utf8')

    childProcess.stdout.on('data', (chunk: string) => {
      stdout += chunk
    })

    childProcess.stderr.on('data', (chunk: string) => {
      stderr += chunk
    })

    const timeout = setTimeout(() => {
      childProcess.kill('SIGTERM')
      reject(new Error(`Chromler command timed out after ${CLI_TIMEOUT_MS}ms: ${args.join(' ')}`))
    }, CLI_TIMEOUT_MS)

    childProcess.on('error', (error) => {
      clearTimeout(timeout)
      reject(error)
    })

    childProcess.on('close', (code, signal) => {
      clearTimeout(timeout)
      resolve({
        code,
        signal,
        stderr,
        stdout,
      })
    })
  })
}

async function runBuiltChromler(args: string[], port?: string): Promise<ChromlerCommandResult> {
  return runCommand('node', ['build/chromler.js', ...args], port)
}

await test('built CLI prints the installed version', { timeout: CLI_TIMEOUT_MS }, async () => {
  const result = await runBuiltChromler(['--version'])

  assert.equal(result.code, 0)
  assert.equal(result.signal, null)
  assert.equal(result.stdout.trim(), getCliVersion())
  assert.equal(result.stderr.trim(), '')
})

await test('built CLI prints the runtime browser version', { timeout: CLI_TIMEOUT_MS }, async () => {
  const result = await runBuiltChromler(['--browser-version'])

  assert.equal(result.code, 0)
  assert.equal(result.signal, null)
  assert.match(
    result.stdout.trim(),
    new RegExp(`^${escapeForRegExp(getCliVersion())} \\((Chromium|Chrome) \\d+\\.\\d+\\.\\d+\\.\\d+\\)$`),
  )
  assert.equal(result.stderr.trim(), '')
})

await test('built CLI also runs when invoked through a symlinked entry path', { timeout: CLI_TIMEOUT_MS }, async () => {
  const temporaryDirectory = await mkdtemp(join(tmpdir(), 'chromler-cli-'))
  const symlinkPath = join(temporaryDirectory, 'chromler.js')

  await symlink(resolvePath(projectRoot, 'build/chromler.js'), symlinkPath)

  try {
    const result = await runCommand('node', [symlinkPath, '--version'])

    assert.equal(result.code, 0)
    assert.equal(result.signal, null)
    assert.equal(result.stdout.trim(), getCliVersion())
    assert.equal(result.stderr.trim(), '')
  } finally {
    await rm(temporaryDirectory, { force: true, recursive: true })
  }
})

await test('built CLI prints help and rejects unknown flags clearly', { timeout: CLI_TIMEOUT_MS }, async () => {
  const helpResult = await runBuiltChromler(['--help'])
  assert.equal(helpResult.code, 0)
  assert.equal(helpResult.signal, null)
  assert.match(helpResult.stdout, /--browser-version/)
  assert.match(helpResult.stdout, /--fingerprint-profile/)

  const unknownFlagResult = await runBuiltChromler(['--definitely-not-valid'])
  assert.equal(unknownFlagResult.code, 1)
  assert.equal(unknownFlagResult.signal, null)
  assert.match(unknownFlagResult.stderr, /Unknown option/)
  assert.match(unknownFlagResult.stderr, /Usage: chromler/)
})

await test('built CLI crawls a local page successfully', { timeout: CLI_TIMEOUT_MS }, async (t) => {
  const server = createServer((_request, response) => {
    response.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
    response.end('<!doctype html><html><body><main><h1>Local chromler smoke test</h1></main></body></html>')
  })

  await new Promise<void>((resolve) => {
    server.listen(0, '127.0.0.1', () => resolve())
  })

  try {
    const address = server.address()

    if (!address || typeof address === 'string') {
      throw new Error('Expected an ephemeral TCP address for the local test server')
    }

    const worker = await startFixtureWorker(`http://127.0.0.1:${address.port}`)
    t.after(worker.close)
    const result = await runBuiltChromler([worker.origin], worker.port)

    assert.equal(result.code, 0)
    assert.equal(result.signal, null)
    assert.match(result.stdout, /Local chromler smoke test/)
    assert.equal(result.stderr.trim(), '')
  } finally {
    await new Promise<void>((resolve, reject) => {
      server.close((error) => {
        if (error) {
          reject(error)
          return
        }

        resolve()
      })
    })
  }
})

await test('programmatic crawl API returns content and runtime metadata', { timeout: CLI_TIMEOUT_MS }, async (t) => {
  const server = createServer((_request, response) => {
    response.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
    response.end('<!doctype html><html><body><main><h1>Programmatic chromler smoke test</h1></main></body></html>')
  })

  await new Promise<void>((resolve) => {
    server.listen(0, '127.0.0.1', () => resolve())
  })

  try {
    const address = server.address()

    if (!address || typeof address === 'string') {
      throw new Error('Expected an ephemeral TCP address for the local test server')
    }

    const worker = await startFixtureWorker('http://127.0.0.1:' + address.port)
    t.after(worker.close)
    const previous = process.env.CHROMLER_API_PORT
    process.env.CHROMLER_API_PORT = worker.port
    t.after(() => {
      if (previous === undefined) delete process.env.CHROMLER_API_PORT
      else process.env.CHROMLER_API_PORT = previous
    })
    const result = await crawl(worker.origin, { pageLoadTimeoutMs: 30000 })
    assert.equal(result.targetUrl, worker.origin + '/')
    assert.match(result.content, /Programmatic chromler smoke test/)
    assert.ok(result.browserFingerprintProfile.id.length > 0)
    assert.match(result.browserRuntimeInfo.name, /Chromium|Chrome/)
  } finally {
    await new Promise<void>((resolve, reject) => {
      server.close((error) => {
        if (error) {
          reject(error)
          return
        }

        resolve()
      })
    })
  }
})

await test('built CLI applies the native anti-bot runtime evasions', { timeout: CLI_TIMEOUT_MS }, async (t) => {
  const server = createServer((_request, response) => {
    response.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
    response.end(`<!doctype html>
<html>
  <body>
    <script>
      (() => {
        const canvas = document.createElement('canvas')
        const gl = canvas.getContext('webgl') || canvas.getContext('experimental-webgl')
        const webglVendorBeforeExtension = gl && gl.getParameter(37445)
        const debugInfo = gl && gl.getExtension('WEBGL_debug_renderer_info')
        let webglRejectsInvalidReceiver = false
        try {
          WebGLRenderingContext.prototype.getParameter.call({}, 37445)
        } catch (error) {
          webglRejectsInvalidReceiver = error instanceof TypeError
        }
        const diagnostics = {
          navigatorOwnProperties: ['appVersion', 'language', 'languages', 'platform', 'userAgent', 'vendor']
            .filter(key => Object.hasOwn(navigator, key)),
          screenOwnProperties: Object.getOwnPropertyNames(screen),
          outerWidthGetter: Function.prototype.toString.call(Object.getOwnPropertyDescriptor(window, 'outerWidth').get),
          platform: navigator.platform,
          pluginsLength: navigator.plugins.length,
          pluginsType: Object.prototype.toString.call(navigator.plugins),
          webdriverInNavigator: 'webdriver' in navigator,
          webdriverInNavigatorPrototype: 'webdriver' in Navigator.prototype,
          webdriverValue: navigator.webdriver ?? null,
          webglRenderer: debugInfo ? gl.getParameter(debugInfo.UNMASKED_RENDERER_WEBGL) : null,
          webglVendor: debugInfo ? gl.getParameter(debugInfo.UNMASKED_VENDOR_WEBGL) : null,
          webglVendorBeforeExtension,
          webglRejectsInvalidReceiver,
          windowChromeType: typeof window.chrome,
        }

        const diagnosticsNode = document.createElement('pre')
        diagnosticsNode.id = 'diagnostics'
        diagnosticsNode.textContent = JSON.stringify(diagnostics)
        document.body.replaceChildren(diagnosticsNode)
      })()
    </script>
  </body>
</html>`)
  })

  await new Promise<void>((resolve) => {
    server.listen(0, '127.0.0.1', () => resolve())
  })

  try {
    const address = server.address()

    if (!address || typeof address === 'string') {
      throw new Error('Expected an ephemeral TCP address for the local test server')
    }

    const worker = await startFixtureWorker(`http://127.0.0.1:${address.port}`)
    t.after(worker.close)
    const result = await runBuiltChromler([worker.origin], worker.port)
    const diagnostics = extractBrowserDiagnostics(result.stdout)

    assert.equal(result.code, 0)
    assert.equal(result.signal, null)
    assert.equal(result.stderr.trim(), '')
    assert.equal(diagnostics.windowChromeType, 'object')
    assert.equal(diagnostics.pluginsLength > 0, true)
    assert.equal(diagnostics.pluginsType, '[object PluginArray]')
    assert.deepEqual(diagnostics.navigatorOwnProperties, [])
    assert.deepEqual(diagnostics.screenOwnProperties, [])
    assert.match(diagnostics.outerWidthGetter, /\[native code\]/)
    assert.equal(diagnostics.webdriverInNavigator, true)
    assert.equal(diagnostics.webdriverInNavigatorPrototype, true)
    assert.equal(diagnostics.webdriverValue, false)
    assert.match(diagnostics.platform, /^(Win32|MacIntel)$/)
    assert.equal(matchesCuratedWebGlFingerprint(diagnostics), true)
    assert.equal(diagnostics.webglVendorBeforeExtension, null)
    assert.equal(diagnostics.webglRejectsInvalidReceiver, true)

    if (diagnostics.platform === 'Win32') {
      assert.match(diagnostics.webglVendor ?? '', /(Intel|AMD|NVIDIA)/)
      assert.match(diagnostics.webglRenderer ?? '', /Direct3D11/)
    }

    if (diagnostics.platform === 'MacIntel') {
      assert.match(diagnostics.webglVendor ?? '', /Apple/)
      assert.match(diagnostics.webglRenderer ?? '', /Metal Renderer/)
    }
  } finally {
    await new Promise<void>((resolve, reject) => {
      server.close((error) => {
        if (error) {
          reject(error)
          return
        }

        resolve()
      })
    })
  }
})

await test(
  'built CLI keeps worker globals and device metrics aligned with the selected profile',
  {
    timeout: CLI_TIMEOUT_MS,
  },
  async (t) => {
    const server = createServer((request, response) => {
      if (request.url === '/worker.js') {
        response.writeHead(200, { 'Content-Type': 'application/javascript; charset=utf-8' })
        response.end(`(() => {
        const canvas = new OffscreenCanvas(32, 32)
        const gl = canvas.getContext('webgl') || canvas.getContext('experimental-webgl')
        const debugInfo = gl && gl.getExtension('WEBGL_debug_renderer_info')

        self.postMessage({
          languages: navigator.languages,
          platform: navigator.platform,
          ua: navigator.userAgent,
          uaDataPlatform: navigator.userAgentData?.platform ?? null,
          webglRenderer: debugInfo ? gl.getParameter(debugInfo.UNMASKED_RENDERER_WEBGL) : null,
          webglVendor: debugInfo ? gl.getParameter(debugInfo.UNMASKED_VENDOR_WEBGL) : null,
        })
      })()`)
        return
      }

      response.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
      response.end(`<!doctype html>
<html>
  <body>
    <script>
      (() => {
        const search = (feature, max = 3000) => {
          for (let value = 0; value <= max; value += 1) {
            if (matchMedia(
              '(' + feature + ': ' + value + 'px)'
            ).matches) {
              return value
            }
          }

          return -1
        }

        const worker = new Worker('/worker.js')
        worker.onmessage = (event) => {
          const diagnostics = {
            deviceHeight: search('device-height'),
            deviceWidth: search('device-width'),
            innerHeight,
            innerWidth,
            platform: navigator.platform,
            screenHeight: screen.height,
            screenWidth: screen.width,
            worker: event.data,
          }

          const diagnosticsNode = document.createElement('pre')
          diagnosticsNode.id = 'worker-screen-diagnostics'
          diagnosticsNode.textContent = JSON.stringify(diagnostics)
          document.body.replaceChildren(diagnosticsNode)
        }
      })()
    </script>
  </body>
</html>`)
    })

    await new Promise<void>((resolve) => {
      server.listen(0, '127.0.0.1', () => resolve())
    })

    try {
      const address = server.address()

      if (!address || typeof address === 'string') {
        throw new Error('Expected an ephemeral TCP address for the local test server')
      }

      const worker = await startFixtureWorker(`http://127.0.0.1:${address.port}`)
      t.after(worker.close)
      const result = await runBuiltChromler([worker.origin], worker.port)
      const diagnostics = extractWorkerAndScreenDiagnostics(result.stdout)

      assert.equal(result.code, 0)
      assert.equal(result.signal, null)
      assert.equal(result.stderr.trim(), '')
      assert.equal(diagnostics.deviceWidth, diagnostics.screenWidth)
      assert.equal(diagnostics.deviceHeight, diagnostics.screenHeight)
      assert.equal(diagnostics.innerWidth <= diagnostics.screenWidth, true)
      assert.equal(diagnostics.innerHeight <= diagnostics.screenHeight, true)
      assert.equal(diagnostics.worker.platform, diagnostics.platform)
      assert.equal(diagnostics.worker.languages.length > 0, true)
      assert.equal(matchesCuratedWorkerWebGlFingerprint(diagnostics), true)

      if (diagnostics.platform === 'Win32') {
        assert.match(diagnostics.worker.ua, /Windows NT 10\.0/)
        assert.doesNotMatch(diagnostics.worker.ua, /Linux x86_64|HeadlessChrome/)
        assert.equal(diagnostics.worker.uaDataPlatform, 'Windows')
      }

      if (diagnostics.platform === 'MacIntel') {
        assert.match(diagnostics.worker.ua, /Macintosh; Intel Mac OS X 10_15_7/)
        assert.doesNotMatch(diagnostics.worker.ua, /Linux x86_64|HeadlessChrome/)
        assert.equal(diagnostics.worker.uaDataPlatform, 'macOS')
      }
    } finally {
      await new Promise<void>((resolve, reject) => {
        server.close((error) => {
          if (error) {
            reject(error)
            return
          }

          resolve()
        })
      })
    }
  },
)

await test('CLI failures keep signed URLs private and later calls observe the same cooldown', async (t) => {
  let requests = 0
  const site = createServer((_req, res) => {
    requests++
    res.writeHead(429, { 'Retry-After': '60' }).end('rate limited')
  })
  await new Promise<void>((resolve) => site.listen(0, '127.0.0.1', resolve))
  t.after(() => {
    site.closeAllConnections()
    site.close()
  })
  const address = site.address()
  assert.ok(address && typeof address !== 'string')
  const worker = await startFixtureWorker('http://127.0.0.1:' + address.port, { crawlDeadlineMs: 2000 })
  t.after(worker.close)
  const target = worker.origin + '/private-document?signature=fixture-value'
  const first = await runBuiltChromler([target], worker.port)
  assert.equal(first.code, 1)
  assert.match(first.stderr, /429/)
  assert.doesNotMatch(first.stderr, /private-document|signature|fixture-value/)
  const second = await runBuiltChromler([target], worker.port)
  assert.equal(second.code, 1)
  assert.equal(requests, 1)
})
