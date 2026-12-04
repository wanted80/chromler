import { type CDPSession, type Page } from 'puppeteer'

import {
  type BrowserFingerprintProfile,
  type BrowserNavigatorProfile,
  type BrowserScreenProfile,
  type BrowserUserAgentOverride,
  type BrowserWebGlProfile,
  type BrowserWindowProfile,
  getBrowserUserAgentOverride,
} from './profiles.ts'

type BrowserRuntimeUserAgentProfile = BrowserUserAgentOverride & {
  appVersion: string
}

export type BrowserRuntimeEvasionProfile = {
  native?: boolean
  navigator: BrowserNavigatorProfile
  screen: BrowserScreenProfile
  userAgent: BrowserRuntimeUserAgentProfile
  webgl: BrowserWebGlProfile
  window: BrowserWindowProfile
}

// These mirror the default preset in `presets.json` and stay exported for callers/tests that want a stable baseline.
export const DEFAULT_WEBGL_VENDOR = 'Google Inc. (Intel)'
export const DEFAULT_WEBGL_RENDERER = 'ANGLE (Intel, Intel(R) UHD Graphics 630 Direct3D11 vs_5_0 ps_5_0, D3D11)'

export function getBrowserWebGlProfile(browserFingerprintProfile: BrowserFingerprintProfile): BrowserWebGlProfile {
  return {
    ...browserFingerprintProfile.webgl,
  }
}

export function getBrowserRuntimeEvasionProfile(
  browserFingerprintProfile: BrowserFingerprintProfile,
  browserVersion: string,
): BrowserRuntimeEvasionProfile {
  const userAgentOverride = getBrowserUserAgentOverride(browserFingerprintProfile, browserVersion)

  return {
    native: browserFingerprintProfile.native,
    navigator: browserFingerprintProfile.navigator,
    screen: browserFingerprintProfile.screen,
    userAgent: {
      ...userAgentOverride,
      appVersion: userAgentOverride.userAgent.replace(/^Mozilla\//, ''),
    },
    webgl: getBrowserWebGlProfile(browserFingerprintProfile),
    window: browserFingerprintProfile.window,
  }
}

/** Chromium can report zero outer dimensions until a new document's first frame. */
export function applyWindowInitializationFallback(
  browserWindow: object,
  bounds: Pick<BrowserWindowProfile, 'outerWidth' | 'outerHeight'>,
): void {
  for (const property of ['outerWidth', 'outerHeight'] as const) {
    const descriptor = Object.getOwnPropertyDescriptor(browserWindow, property)
    // oxlint-disable-next-line typescript/unbound-method -- Reflect.apply supplies the native getter's receiver.
    if (!descriptor?.get || !descriptor.configurable || Reflect.apply(descriptor.get, browserWindow, []) !== 0) {
      continue
    }
    // oxlint-disable-next-line typescript/unbound-method -- The proxy forwards the original receiver unchanged.
    const getter = new Proxy(descriptor.get, {
      apply(target, thisArg, args) {
        const actual: unknown = Reflect.apply(target, thisArg, args)
        if (thisArg !== browserWindow) return actual
        if (actual === 0) return bounds[property]
        if (Object.getOwnPropertyDescriptor(browserWindow, property)?.get === getter) {
          Object.defineProperty(browserWindow, property, descriptor)
        }
        return actual
      },
    })
    Object.defineProperty(browserWindow, property, { ...descriptor, get: getter })
  }
}

function applySharedRuntimeEvasions(browserRuntimeProfile: BrowserRuntimeEvasionProfile): void {
  type InjectedBrowserGlobal = typeof globalThis & {
    WebGL2RenderingContext?: InjectedWebGlContextConstructor
    WebGLRenderingContext?: InjectedWebGlContextConstructor
  }

  type InjectedWebGlContextConstructor = {
    prototype?: {
      getParameter?: (parameter: number) => unknown
    }
  }

  const WEBGL_UNMASKED_VENDOR = 37445
  const WEBGL_UNMASKED_RENDERER = 37446
  const browserGlobal = globalThis as InjectedBrowserGlobal

  // CDP does not reach every worker or newly created iframe. Only supply a
  // fallback for values Chromium did not apply, preserving receiver validation.
  {
    const navigatorObject = browserGlobal.navigator
    const prototype = Object.getPrototypeOf(navigatorObject) as object
    const isChildFrame = 'document' in browserGlobal && Reflect.get(browserGlobal, 'top') !== browserGlobal
    const values: Record<string, unknown> = {
      appVersion: browserRuntimeProfile.userAgent.appVersion,
      language: browserRuntimeProfile.navigator.language,
      languages: Object.freeze([...browserRuntimeProfile.navigator.languages]),
      platform: browserRuntimeProfile.navigator.platform,
      userAgent: browserRuntimeProfile.userAgent.userAgent,
      vendor: browserRuntimeProfile.navigator.vendor,
    }
    for (const [property, value] of Object.entries(values)) {
      // A detached iframe can lose its CDP platform override. Retain the profile
      // in child realms even when the native getter currently returns it.
      if (!isChildFrame && JSON.stringify(Reflect.get(navigatorObject, property)) === JSON.stringify(value)) {
        continue
      }
      const descriptor = Object.getOwnPropertyDescriptor(prototype, property)
      if (!descriptor?.get || !descriptor.configurable) {
        continue
      }
      Object.defineProperty(prototype, property, {
        ...descriptor,
        // oxlint-disable-next-line typescript/unbound-method -- The proxy calls the getter with Reflect.apply and thisArg.
        get: new Proxy(descriptor.get, {
          apply(target, thisArg, args) {
            Reflect.apply(target, thisArg, args)
            return value
          },
        }),
      })
    }
  }

  const replaceFunctionWithProxy = (
    target: object | undefined,
    property: string,
    proxyHandler: ProxyHandler<(parameter: number) => unknown>,
  ): void => {
    if (!target) {
      return
    }

    const descriptor = Object.getOwnPropertyDescriptor(target, property)
    const originalValue: unknown = descriptor?.value

    if (typeof originalValue !== 'function') {
      return
    }

    const proxiedValue = new Proxy(originalValue as (parameter: number) => unknown, proxyHandler)
    Object.defineProperty(target, property, {
      ...descriptor,
      value: proxiedValue,
    })
  }

  const patchWebGlContext = (contextConstructor: InjectedWebGlContextConstructor | undefined): void => {
    replaceFunctionWithProxy(contextConstructor?.prototype, 'getParameter', {
      apply(target, thisArg, argArray) {
        const parameter: unknown = argArray[0]
        const result: unknown = Reflect.apply(target, thisArg, argArray)

        if (parameter === WEBGL_UNMASKED_VENDOR && typeof result === 'string') {
          return browserRuntimeProfile.webgl.vendor
        }

        if (parameter === WEBGL_UNMASKED_RENDERER && typeof result === 'string') {
          return browserRuntimeProfile.webgl.renderer
        }

        return result
      },
    })
  }

  // Native mode retains the real GPU and WebGL implementation in every realm.
  if (browserRuntimeProfile.native) return

  // Page navigator values use Chromium's own getters through CDP.
  patchWebGlContext(browserGlobal.WebGLRenderingContext)
  patchWebGlContext(browserGlobal.WebGL2RenderingContext)
}

function createWorkerRuntimeEvasionExpression(browserRuntimeProfile: BrowserRuntimeEvasionProfile): string {
  return `(() => {
    const browserRuntimeProfile = ${JSON.stringify(browserRuntimeProfile)}
    const applySharedRuntimeEvasions = ${applySharedRuntimeEvasions.toString()}
    applySharedRuntimeEvasions(browserRuntimeProfile)
  })()`
}

async function applyWorkerRuntimeEvasions(
  pageClient: CDPSession,
  browserRuntimeProfile: BrowserRuntimeEvasionProfile,
): Promise<void> {
  const connection = pageClient.connection() as {
    session: (sessionId: string) => CDPSession | undefined
  }

  pageClient.on(
    'Target.attachedToTarget',
    (event: {
      sessionId: string
      targetInfo: {
        type: string
      }
    }) => {
      void (async () => {
        const childSession = connection.session(event.sessionId)

        if (!childSession) {
          return
        }

        try {
          if (['worker', 'shared_worker', 'service_worker'].includes(event.targetInfo.type)) {
            const { appVersion: _appVersion, ...workerUserAgentOverride } = browserRuntimeProfile.userAgent

            await childSession.send('Emulation.setUserAgentOverride', workerUserAgentOverride)
            await childSession.send('Runtime.enable')
            await childSession.send('Runtime.evaluate', {
              expression: createWorkerRuntimeEvasionExpression(browserRuntimeProfile),
            })
          }
        } catch {
          // Some attached targets or protocol methods are not patchable; resume them quietly.
        } finally {
          try {
            await childSession.send('Runtime.runIfWaitingForDebugger')
          } catch {
            // Ignore already-resumed or non-runtime targets.
          }
        }
      })().catch(() => {
        // A target can detach before its child session can be inspected.
      })
    },
  )

  await pageClient.send('Target.setAutoAttach', {
    autoAttach: true,
    flatten: true,
    waitForDebuggerOnStart: true,
  })
}

function createPageRuntimeEvasionExpression(browserRuntimeProfile: BrowserRuntimeEvasionProfile): string {
  return `(() => {
    const browserRuntimeProfile = ${JSON.stringify(browserRuntimeProfile)}
    const applySharedRuntimeEvasions = ${applySharedRuntimeEvasions.toString()}
    const applyWindowInitializationFallback = ${applyWindowInitializationFallback.toString()}
    if (globalThis.top === globalThis) {
      applyWindowInitializationFallback(globalThis, browserRuntimeProfile.window)
    }
    applySharedRuntimeEvasions(browserRuntimeProfile)
  })()`
}

export async function applyBrowserRuntimeEvasions(
  page: Page,
  browserFingerprintProfile: BrowserFingerprintProfile,
  browserVersion: string,
  pageClient: CDPSession,
): Promise<void> {
  const browserRuntimeProfile = getBrowserRuntimeEvasionProfile(browserFingerprintProfile, browserVersion)

  await applyWorkerRuntimeEvasions(pageClient, browserRuntimeProfile)
  await page.evaluateOnNewDocument(createPageRuntimeEvasionExpression(browserRuntimeProfile))
}
