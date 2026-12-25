import { spawn } from 'node:child_process'
import { launch, type Browser, type LaunchOptions } from 'puppeteer'
import { browserTimingDefaults } from './operational-settings.ts'

/** A headed browser uses a real X display; each browser owns and closes its display. */
export async function launchChrome(
  options: LaunchOptions,
  screen = { width: 1920, height: 1080 },
  softwareRendering = false,
): Promise<Browser> {
  if (softwareRendering)
    options = { ...options, args: [...(options.args ?? []), '--use-gl=angle', '--use-angle=swiftshader'] }
  if (options.headless !== false) return launch(options)
  const timeoutMs = options.timeout || browserTimingDefaults.launchTimeoutMs
  const deadline = Date.now() + timeoutMs
  const display = spawn(
    'Xvfb',
    ['-displayfd', '3', '-screen', '0', `${screen.width}x${screen.height}x24`, '-nolisten', 'tcp'],
    { stdio: ['ignore', 'ignore', 'ignore', 'pipe'] },
  )
  try {
    const number = await new Promise<string>((resolve, reject) => {
      const output = display.stdio[3]
      let received = ''
      const cleanup = () => {
        clearTimeout(timer)
        display.off('error', fail)
        display.off('exit', exited)
        output?.off('data', ready)
      }
      const fail = (error: Error) => {
        cleanup()
        reject(error)
      }
      const exited = () => fail(new Error('Virtual display exited before becoming ready'))
      const ready = (chunk: Buffer) => {
        received += chunk.toString()
        if (received.length > 32) {
          fail(new Error('Invalid virtual display response'))
          return
        }
        if (!received.includes('\n')) return
        const value = received.trim()
        if (!/^\d+$/.test(value)) {
          fail(new Error('Invalid virtual display number'))
          return
        }
        cleanup()
        resolve(value)
      }
      const timer = setTimeout(() => fail(new Error('Virtual display launch timed out')), timeoutMs)
      display.once('error', fail)
      display.once('exit', exited)
      output?.on('data', ready)
    })
    if (Date.now() >= deadline) throw new Error('Browser launch deadline was exceeded')
    const browser = await launch({
      ...options,
      timeout: Math.max(1, deadline - Date.now()),
      env: { ...process.env, ...options.env, DISPLAY: ':' + number },
    })
    browser.once('disconnected', () => display.kill())
    return browser
  } catch (error) {
    display.kill()
    throw error
  }
}
