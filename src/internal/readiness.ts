import type { Page } from 'puppeteer'
import { getCreepjsCheckTargetKey, type CreepjsCheckTargetKey } from './creepjs.ts'

type CreepjsDashboardBrowserDocument = {
  querySelector: (selector: string) => {
    textContent?: string | null
  } | null
  querySelectorAll: (selector: string) => Iterable<{
    closest?: (selector: string) => {
      textContent?: string | null
    } | null
    parentElement?: {
      textContent?: string | null
    } | null
    textContent?: string | null
  }>
}

function isCreepjsDashboardReady(): boolean {
  const browserDocument = (globalThis as { document?: CreepjsDashboardBrowserDocument }).document
  const normalize = (value: string | null | undefined): string => (value || '').replace(/\s+/g, ' ').trim()
  const isZeroHash = (value: string): boolean => {
    const compactValue = normalize(value).replace(/[^a-f0-9]/gi, '')
    return compactValue.length > 0 && /^0+$/u.test(compactValue)
  }
  const hasMeaningfulValue = (value: string): boolean => {
    const normalizedValue = normalize(value)

    if (!normalizedValue || /computing/i.test(normalizedValue) || isZeroHash(normalizedValue)) {
      return false
    }

    return normalizedValue.split('|').some((part) => {
      const normalizedPart = normalize(part)

      if (!normalizedPart) {
        return false
      }

      const separatorIndex = normalizedPart.indexOf(':')
      return separatorIndex >= 0
        ? normalize(normalizedPart.slice(separatorIndex + 1)).length > 0
        : /[a-z0-9]/i.test(normalizedPart)
    })
  }
  const getSectionText = (label: string): string => {
    const strong = [...(browserDocument?.querySelectorAll('strong') ?? [])].find(
      (node) => normalize(node.textContent) === label,
    )
    const container = strong?.closest?.('.relative, .col-six, .col-four, .col-twelve') || strong?.parentElement
    return normalize(container?.textContent?.replace(label, ''))
  }
  const dashboardText = normalize(browserDocument?.querySelector('#fingerprint-data')?.textContent)
  const fingerprintId = normalize(
    browserDocument?.querySelector('#fingerprint-data .fingerprint-header .ellipsis-all')?.textContent,
  ).replace(/^FP ID:\s*/i, '')
  const fuzzyFingerprint = normalize(
    browserDocument?.querySelector('#fuzzy-fingerprint .fuzzy-fp')?.textContent,
  ).replace(/^Fuzzy:\s*/i, '')
  const dashboardCoreVisible = ['Headless', 'WebGL', 'Status'].every((label) => dashboardText.includes(label))
  const dashboardComplete =
    hasMeaningfulValue(fingerprintId) &&
    hasMeaningfulValue(fuzzyFingerprint) &&
    ['Headless', 'Resistance', 'WebGL'].every((label) => hasMeaningfulValue(getSectionText(label)))

  return dashboardCoreVisible && dashboardComplete
}

async function waitForCreepjsDashboardReady(page: Page, timeoutMs: number): Promise<void> {
  await page.waitForSelector('#fingerprint-data', {
    timeout: timeoutMs,
  })
  await page.waitForFunction(
    isCreepjsDashboardReady,
    {
      timeout: timeoutMs,
    },
    Date.now(),
  )
}

const CREEPJS_READY_EXPRESSIONS: Partial<Record<CreepjsCheckTargetKey, string>> = {
  fonts: `(() => {
    const text = document.querySelector('#fingerprint-data')?.textContent ?? ''
    return text.includes('FontFaceSet') && text.includes('TextMetrics') && text.includes('Lengths')
  })()`,
  iframes: `(() => Boolean(document.querySelector('#fingerprint-data .test-output .pass, #fingerprint-data .test-output .fail')))()`,
  screen: `(() => {
    const text = document.querySelector('#fingerprint-data')?.textContent ?? ''
    return text.includes('@media search:') && text.includes('devicePixelRatio:') && text.includes('orientation type:')
  })()`,
  timezone: `(() => Boolean(document.querySelector('#fingerprint-data .pass, #fingerprint-data .fail, #fingerprint-data .warn')))()`,
  window: `(() => {
    const text = document.querySelector('#fingerprint-data')?.textContent ?? ''
    return text.includes('reported user agent:') && text.includes('our guess:')
  })()`,
  workers: `(() => {
    const text = document.querySelector('#fingerprint-data')?.textContent ?? ''
    return (
      text.includes('Window compared to WorkerGlobalScope') &&
      text.includes('Dedicated') &&
      text.includes('Shared') &&
      text.includes('Service')
    )
  })()`,
}

async function waitForCreepjsReadyExpression(page: Page, expression: string, timeoutMs: number): Promise<void> {
  await page.waitForFunction(expression, {
    timeout: timeoutMs,
  })
}

export async function waitForCreepjsPageReady(page: Page, targetUrl: string, timeoutMs: number): Promise<void> {
  const targetKey = getCreepjsCheckTargetKey(targetUrl)

  if (!targetKey) {
    throw new Error(`Unsupported CreepJS page target: ${targetUrl}`)
  }

  if (targetKey === 'dashboard') {
    await waitForCreepjsDashboardReady(page, timeoutMs)
    return
  }

  const readyExpression = CREEPJS_READY_EXPRESSIONS[targetKey]

  if (readyExpression) {
    await waitForCreepjsReadyExpression(page, readyExpression, timeoutMs)
  }
}
