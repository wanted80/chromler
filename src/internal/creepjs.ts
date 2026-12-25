import { load, type CheerioAPI } from 'cheerio'

export type CreepjsCheckStatus = 'failed' | 'info' | 'passed'
export type CreepjsCheckOverallResult = 'FAIL' | 'PASS' | 'INCOMPLETE'
export type CreepjsCheckSectionKind = 'dashboard' | 'test'
export type CreepjsCheckTargetKey = 'dashboard' | 'fonts' | 'iframes' | 'screen' | 'timezone' | 'window' | 'workers'

export type CreepjsCheckRow = {
  label: string
  status: CreepjsCheckStatus
  value: string
}

export type CreepjsCheckSection = {
  kind: CreepjsCheckSectionKind
  name: string
  rows: CreepjsCheckRow[]
  url: string
}

export type CreepjsCheckTarget = {
  key: CreepjsCheckTargetKey
  kind: CreepjsCheckSectionKind
  name: string
  url: string
}

export type CreepjsCheckPageHtml = {
  html: string
  url: string
}

export type CreepjsCheckReport = {
  explicitCheckCount: number
  failedCount: number
  infoCount: number
  passedCount: number
  sections: CreepjsCheckSection[]
  totalCount: number
}

export type CreepjsCheckJsonSection = {
  explicitCheckCount: number
  failedCount: number
  infoCount: number
  kind: CreepjsCheckSectionKind
  name: string
  passedCount: number
  rows: CreepjsCheckRow[]
  totalCount: number
  url: string
}

export type CreepjsCheckJsonReport = {
  complete: boolean
  explicitCheckCount: number
  failedCount: number
  infoCount: number
  overallResult: CreepjsCheckOverallResult
  passedCount: number
  runtimeVersion?: string
  sections: CreepjsCheckJsonSection[]
  totalCount: number
  url?: string
}

export type CreepjsCheckReportFormatOptions = {
  runtimeVersion?: string
  url?: string
}

export const DEFAULT_CREEPJS_URL = 'https://abrahamjuliot.github.io/creepjs/'
export const DEFAULT_CREEPJS_TIMEOUT_MS = 120000
const DEFAULT_CREEPJS_ORIGIN = new URL(DEFAULT_CREEPJS_URL).origin
export const DEFAULT_CREEPJS_CHECK_TARGETS: readonly CreepjsCheckTarget[] = [
  {
    key: 'dashboard',
    kind: 'dashboard',
    name: 'Main dashboard',
    url: DEFAULT_CREEPJS_URL,
  },
  {
    key: 'workers',
    kind: 'test',
    name: 'Workers',
    url: new URL('tests/workers.html', DEFAULT_CREEPJS_URL).toString(),
  },
  {
    key: 'iframes',
    kind: 'test',
    name: 'Iframes',
    url: new URL('tests/iframes.html', DEFAULT_CREEPJS_URL).toString(),
  },
  {
    key: 'fonts',
    kind: 'test',
    name: 'Fonts',
    url: new URL('tests/fonts.html', DEFAULT_CREEPJS_URL).toString(),
  },
  {
    key: 'timezone',
    kind: 'test',
    name: 'Timezone',
    url: new URL('tests/timezone.html', DEFAULT_CREEPJS_URL).toString(),
  },
  {
    key: 'window',
    kind: 'test',
    name: 'Window Version',
    url: new URL('tests/window.html', DEFAULT_CREEPJS_URL).toString(),
  },
  {
    key: 'screen',
    kind: 'test',
    name: 'Screen',
    url: new URL('tests/screen.html', DEFAULT_CREEPJS_URL).toString(),
  },
] as const

const CREEPJS_TARGET_KEYS_BY_PATH = new Map<string, CreepjsCheckTargetKey>([
  ['/creepjs/', 'dashboard'],
  ['/creepjs/index.html', 'dashboard'],
  ['/creepjs/tests/workers.html', 'workers'],
  ['/creepjs/tests/iframes.html', 'iframes'],
  ['/creepjs/tests/fonts.html', 'fonts'],
  ['/creepjs/tests/timezone.html', 'timezone'],
  ['/creepjs/tests/window.html', 'window'],
  ['/creepjs/tests/screen.html', 'screen'],
])
const NOISY_SELECTOR = [
  'style',
  'script',
  'input',
  'button',
  'canvas',
  'svg',
  'img',
  'picture',
  'source',
  'template',
  '.modal-container',
  '.modal-open-btn',
  '.modal-close-btn',
  '[id^="toggle-"]',
  '[class*="modal-creep"]',
  'label',
].join(', ')

function normalizeWhitespace(value: string): string {
  return value
    .replace(/\u00a0/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
}

function getNormalizedElementText(element: ReturnType<CheerioAPI>): string {
  const clone = element.clone()
  clone.find('br').replaceWith(' ')
  clone.find(NOISY_SELECTOR).remove()
  return normalizeWhitespace(clone.text())
}

function splitLabelAndValue(value: string): {
  label: string
  value: string
} {
  const normalizedValue = normalizeWhitespace(value.replace(/^[✔✖]\s*/, ''))
  const separatorIndex = normalizedValue.indexOf(':')

  if (separatorIndex < 0) {
    return {
      label: normalizedValue.replace(/^[.\s]+/, '') || 'Summary',
      value: '',
    }
  }

  return {
    label: normalizedValue
      .slice(0, separatorIndex)
      .replace(/^[.\s]+/, '')
      .trim(),
    value: normalizedValue.slice(separatorIndex + 1).trim(),
  }
}

function getCreepjsSectionCounts(section: CreepjsCheckSection): {
  explicitCheckCount: number
  failedCount: number
  infoCount: number
  passedCount: number
  totalCount: number
} {
  return section.rows.reduce(
    (counts, row) => {
      if (row.status === 'passed') {
        counts.passedCount += 1
        counts.explicitCheckCount += 1
      } else if (row.status === 'failed') {
        counts.failedCount += 1
        counts.explicitCheckCount += 1
      } else {
        counts.infoCount += 1
      }

      counts.totalCount += 1
      return counts
    },
    {
      explicitCheckCount: 0,
      failedCount: 0,
      infoCount: 0,
      passedCount: 0,
      totalCount: 0,
    },
  )
}

function createRow(label: string, status: CreepjsCheckStatus, value: string): CreepjsCheckRow {
  return {
    label: normalizeWhitespace(label) || 'Summary',
    status,
    value: normalizeWhitespace(value) || 'n/a',
  }
}

function isZeroHash(value: string): boolean {
  const compactValue = value.replace(/[^a-f0-9]/gi, '')
  return compactValue.length > 0 && /^0+$/u.test(compactValue)
}

function hasMeaningfulDashboardValue(value: string): boolean {
  const normalizedValue = normalizeWhitespace(value)

  if (!normalizedValue || /computing/i.test(normalizedValue) || isZeroHash(normalizedValue)) {
    return false
  }

  return normalizedValue.split('|').some((part) => {
    const normalizedPart = normalizeWhitespace(part)

    if (!normalizedPart) {
      return false
    }

    const separatorIndex = normalizedPart.indexOf(':')
    if (separatorIndex >= 0) {
      return normalizeWhitespace(normalizedPart.slice(separatorIndex + 1)).length > 0
    }

    return /[a-z0-9]/i.test(normalizedPart)
  })
}

function getDashboardRowStatus(value: string): CreepjsCheckStatus {
  return hasMeaningfulDashboardValue(value) ? 'info' : 'failed'
}

function getSemanticStatus(element: ReturnType<CheerioAPI>): CreepjsCheckStatus | null {
  const text = getNormalizedElementText(element).toLowerCase()

  if (
    element.is('.fail, .failed, .fake, .bold-fail, .erratic') ||
    element.find('.fail, .failed, .fake, .bold-fail, .erratic').length > 0
  ) {
    return 'failed'
  }

  if (/^(✖|x|fail|failed)\b/u.test(text)) {
    return 'failed'
  }

  if (element.is('.pass, .passed') || element.find('.pass, .passed').length > 0 || /^(✔|pass|passed)\b/u.test(text)) {
    return 'passed'
  }

  return null
}

function getStrongSectionSummary($: CheerioAPI, label: string): string | null {
  const strong = $('strong')
    .filter((_index, element) => normalizeWhitespace($(element).text()) === label)
    .first()

  if (strong.length === 0) {
    return null
  }

  const container = strong.closest('.relative, .col-six, .col-four, .col-twelve').first()
  const source = container.length > 0 ? container : strong.parent()
  const summaryLines: string[] = []

  source.children().each((_index, element) => {
    const child = $(element)

    if (child.is('strong, style, script, span.hash, span.aside-note')) {
      return
    }

    const text = getNormalizedElementText(child)

    if (!text || text === label || /^[\da-f]{8}$/i.test(text) || /^[\d.]+\s*ms$/i.test(text)) {
      return
    }

    summaryLines.push(text)
  })

  return summaryLines.slice(0, 4).join(' | ') || null
}

function extractDashboardSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows: CreepjsCheckRow[] = []
  const fingerprintText = normalizeWhitespace($('#fingerprint-data .fingerprint-header .ellipsis-all').first().text())
  const fingerprintId = fingerprintText.replace(/^FP ID:\s*/i, '').replace(/\s+/g, '')
  const fuzzyFingerprint = normalizeWhitespace($('#fuzzy-fingerprint .fuzzy-fp').first().text()).replace(
    /^Fuzzy:\s*/i,
    '',
  )

  rows.push(createRow('FP ID', getDashboardRowStatus(fingerprintId), fingerprintId || 'not detected'))
  rows.push(createRow('Fuzzy fingerprint', getDashboardRowStatus(fuzzyFingerprint), fuzzyFingerprint || 'not detected'))

  for (const label of ['Headless', 'Resistance', 'WebGL', 'Status']) {
    const summary = getStrongSectionSummary($, label)
    rows.push(createRow(label, getDashboardRowStatus(summary ?? ''), summary ?? 'not detected'))
  }

  for (const label of ['Timezone', 'Intl']) {
    const summary = getStrongSectionSummary($, label)

    if (summary) {
      rows.push(createRow(label, getDashboardRowStatus(summary), summary))
    }
  }

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS dashboard summary rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function hasFailureHighlight(element: ReturnType<CheerioAPI>): boolean {
  const style = element.attr('style')?.toLowerCase() ?? ''
  return style.includes('#ca656e')
}

function hasFailureMarker(element: ReturnType<CheerioAPI>): boolean {
  return (
    getSemanticStatus(element) === 'failed' ||
    hasFailureHighlight(element) ||
    element.find('[style*="#ca656e"]').length > 0
  )
}

function extractWorkersSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows: CreepjsCheckRow[] = []

  $('#fingerprint-data > .flex-grid.relative > div').each((_index, element) => {
    const container = $(element)
    const name = normalizeWhitespace(container.children('strong').first().text())

    if (!name) {
      return
    }

    if (name === 'Window') {
      const baselineSummary = container
        .find('> div')
        .map((_rowIndex, rowElement) => splitLabelAndValue(getNormalizedElementText($(rowElement))))
        .get()
        .filter((row) => row.label === 'platform' || row.label === 'gpu' || row.label === 'tz' || row.label === 'langs')
        .map((row) => `${row.label}: ${row.value}`)
        .slice(0, 4)
        .join(' | ')

      rows.push(createRow(name, 'info', baselineSummary || 'not detected'))
      return
    }

    if (!container.find('.worker > div').length) {
      rows.push(createRow(name, 'info', 'not detected'))
      return
    }

    const mismatchLabels = container
      .find('.worker > div')
      .map((_rowIndex, rowElement) => {
        const row = $(rowElement)

        if (!hasFailureMarker(row)) {
          return null
        }

        return splitLabelAndValue(getNormalizedElementText(row)).label
      })
      .get()
      .filter((label): label is string => Boolean(label))

    const uniqueMismatchLabels = [...new Set(mismatchLabels)]
    rows.push(
      createRow(
        name,
        uniqueMismatchLabels.length > 0 || hasFailureMarker(container) ? 'failed' : 'passed',
        uniqueMismatchLabels.length > 0
          ? `${uniqueMismatchLabels.length} highlighted mismatch(es): ${uniqueMismatchLabels.join(', ')}`
          : 'No highlighted mismatches',
      ),
    )
  })

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS worker rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function extractIframesSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const statusNode = $('#fingerprint-data .test-output .pass, #fingerprint-data .test-output .fail').first()

  if (statusNode.length === 0) {
    throw new Error('Could not extract the CreepJS iframe test status from the rendered HTML')
  }

  const contextCount = $('#fingerprint-data tbody tr').length
  const undefinedCellCount = $('#fingerprint-data td.undefined').length

  return {
    kind: target.kind,
    name: target.name,
    rows: [
      createRow(
        'Iframe consistency',
        statusNode.hasClass('fail') ? 'failed' : 'passed',
        normalizeWhitespace(statusNode.text().replace(/^✔\s*/u, '').replace(/^✖\s*/u, '')) ||
          (statusNode.hasClass('fail') ? 'failed' : 'passed'),
      ),
      createRow('Contexts inspected', 'info', `${contextCount} row(s), ${undefinedCellCount} undefined cell(s)`),
    ],
    url: target.url,
  }
}

function extractFontsSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows = $('#fingerprint-data .col-six.relative')
    .map((_index, element) => {
      const container = $(element)
      const name = normalizeWhitespace(container.children('strong').first().text())
      const firstMetric = container.children('.relative').first()

      if (!name || firstMetric.length === 0) {
        return null
      }

      return createRow(name, 'info', getNormalizedElementText(firstMetric))
    })
    .get()
    .filter((row): row is CreepjsCheckRow => Boolean(row))

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS font summary rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function extractTimezoneSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows: CreepjsCheckRow[] = []
  const seenParents = new Set<unknown>()

  $('#fingerprint-data .pass, #fingerprint-data .fail, #fingerprint-data .warn, #fingerprint-data .erratic').each(
    (_index, element) => {
      const statusMarker = $(element)
      const parent = statusMarker.parent()
      const parentNode = parent.get(0)

      if (!parentNode || seenParents.has(parentNode)) {
        return
      }

      seenParents.add(parentNode)

      const { label, value } = splitLabelAndValue(getNormalizedElementText(parent))
      rows.push(
        createRow(
          label,
          statusMarker.hasClass('pass')
            ? 'passed'
            : statusMarker.hasClass('fail') || statusMarker.hasClass('erratic')
              ? 'failed'
              : 'info',
          value,
        ),
      )
    },
  )

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS timezone rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function extractWindowSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows: CreepjsCheckRow[] = []
  const reportedUserAgentNode = $('#fingerprint-data div')
    .filter((_index, element) => normalizeWhitespace($(element).text()).startsWith('reported user agent:'))
    .last()
  const guessNode = $('#fingerprint-data .block-text').first()

  if (reportedUserAgentNode.length > 0) {
    const { label, value } = splitLabelAndValue(getNormalizedElementText(reportedUserAgentNode))
    rows.push(createRow(label, 'info', value))
  }

  if (guessNode.length > 0) {
    rows.push(createRow('Our guess', 'info', getNormalizedElementText(guessNode)))
  }

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS window-version rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function extractScreenSection($: CheerioAPI, target: CreepjsCheckTarget): CreepjsCheckSection {
  const rows = $('#fingerprint-data .col-six.relative > div')
    .map((_index, element) => {
      const row = $(element)
      const text = getNormalizedElementText(row)

      if (!text || !text.includes(':')) {
        return null
      }

      const { label, value } = splitLabelAndValue(text)
      return createRow(
        label,
        getSemanticStatus(row) === 'failed' || hasFailureHighlight(row) ? 'failed' : 'info',
        value,
      )
    })
    .get()
    .filter((row): row is CreepjsCheckRow => Boolean(row))

  if (rows.length === 0) {
    throw new Error('Could not extract any CreepJS screen rows from the rendered HTML')
  }

  return {
    kind: target.kind,
    name: target.name,
    rows,
    url: target.url,
  }
}

function extractSectionFromPage(target: CreepjsCheckTarget, html: string): CreepjsCheckSection {
  const $ = load(html)

  switch (target.key) {
    case 'dashboard':
      return extractDashboardSection($, target)
    case 'workers':
      return extractWorkersSection($, target)
    case 'iframes':
      return extractIframesSection($, target)
    case 'fonts':
      return extractFontsSection($, target)
    case 'timezone':
      return extractTimezoneSection($, target)
    case 'window':
      return extractWindowSection($, target)
    case 'screen':
      return extractScreenSection($, target)
    default:
      throw new Error('Unknown diagnostic section')
  }
}

export function getCreepjsCheckTargetKey(url: string): CreepjsCheckTargetKey | null {
  let parsedUrl: URL

  try {
    parsedUrl = new URL(url)
  } catch {
    return null
  }

  if (parsedUrl.origin !== DEFAULT_CREEPJS_ORIGIN) {
    return null
  }

  return CREEPJS_TARGET_KEYS_BY_PATH.get(parsedUrl.pathname) ?? null
}

export function extractCreepjsCheckReportFromPages(pages: readonly CreepjsCheckPageHtml[]): CreepjsCheckReport {
  const htmlPagesByKey = new Map<CreepjsCheckTargetKey, string>()

  for (const page of pages) {
    const targetKey = getCreepjsCheckTargetKey(page.url)

    if (!targetKey) {
      continue
    }

    htmlPagesByKey.set(targetKey, page.html)
  }

  const sections = DEFAULT_CREEPJS_CHECK_TARGETS.flatMap((target) => {
    const html = htmlPagesByKey.get(target.key)

    if (!html) {
      return []
    }

    return [extractSectionFromPage(target, html)]
  })

  const counts = sections.reduce(
    (currentCounts, section) => {
      const sectionCounts = getCreepjsSectionCounts(section)
      currentCounts.explicitCheckCount += sectionCounts.explicitCheckCount
      currentCounts.failedCount += sectionCounts.failedCount
      currentCounts.infoCount += sectionCounts.infoCount
      currentCounts.passedCount += sectionCounts.passedCount
      currentCounts.totalCount += sectionCounts.totalCount
      return currentCounts
    },
    {
      explicitCheckCount: 0,
      failedCount: 0,
      infoCount: 0,
      passedCount: 0,
      totalCount: 0,
    },
  )

  if (sections.length === 0 || counts.totalCount === 0) {
    throw new Error('Could not extract any visible CreepJS checks from the crawled HTML')
  }

  return {
    ...counts,
    sections,
  }
}

export function hasCreepjsFailures(report: CreepjsCheckReport): boolean {
  return getCreepjsCheckOverallResult(report) !== 'PASS'
}

function isCreepjsComplete(report: CreepjsCheckReport): boolean {
  const required: Record<CreepjsCheckTargetKey, readonly string[]> = {
    dashboard: ['FP ID', 'Fuzzy fingerprint', 'Headless', 'Resistance', 'WebGL', 'Status'],
    workers: ['Window', 'Dedicated', 'Shared', 'Service'],
    iframes: ['Iframe consistency', 'Contexts inspected'],
    fonts: ['FontFaceSet', 'TextMetrics'],
    timezone: ['system health', 'reported location'],
    window: ['reported user agent', 'Our guess'],
    screen: ['@media search', 'devicePixelRatio', 'orientation type'],
  }
  return (
    DEFAULT_CREEPJS_CHECK_TARGETS.every((target) =>
      report.sections.some(
        (section) =>
          section.url === target.url &&
          required[target.key].every((label) =>
            section.rows.some((row) => row.label.toLowerCase() === label.toLowerCase()),
          ),
      ),
    ) &&
    report.explicitCheckCount > 0 &&
    report.sections.every((section) =>
      section.rows.every(
        (row) =>
          row.value.trim() &&
          !/pending|computing|not available|not detected|unparsed|unknown/i.test(row.value) &&
          !/:\s*$/.test(row.value),
      ),
    )
  )
}

export function getCreepjsCheckOverallResult(report: CreepjsCheckReport): CreepjsCheckOverallResult {
  if (!isCreepjsComplete(report)) return 'INCOMPLETE'
  return report.failedCount > 0 ? 'FAIL' : 'PASS'
}

export function getCreepjsCheckReportJson(
  report: CreepjsCheckReport,
  options: CreepjsCheckReportFormatOptions = {},
): CreepjsCheckJsonReport {
  return {
    complete: isCreepjsComplete(report),
    explicitCheckCount: report.explicitCheckCount,
    failedCount: report.failedCount,
    infoCount: report.infoCount,
    overallResult: getCreepjsCheckOverallResult(report),
    passedCount: report.passedCount,
    runtimeVersion: options.runtimeVersion,
    sections: report.sections.map((section) => {
      const sectionCounts = getCreepjsSectionCounts(section)

      return {
        explicitCheckCount: sectionCounts.explicitCheckCount,
        failedCount: sectionCounts.failedCount,
        infoCount: sectionCounts.infoCount,
        kind: section.kind,
        name: section.name,
        passedCount: sectionCounts.passedCount,
        rows: section.rows,
        totalCount: sectionCounts.totalCount,
        url: section.url,
      }
    }),
    totalCount: report.totalCount,
    url: options.url,
  }
}

function formatStatusLabel(status: CreepjsCheckStatus): string {
  switch (status) {
    case 'failed':
      return 'FAIL'
    case 'passed':
      return 'PASS'
    default:
      return 'INFO'
  }
}

export function formatCreepjsCheckReport(
  report: CreepjsCheckReport,
  options: CreepjsCheckReportFormatOptions = {},
): string {
  const lines = ['CreepJS check']

  if (options.url) {
    lines.push(`URL: ${options.url}`)
  }

  if (options.runtimeVersion) {
    lines.push(`CLI / runtime browser: ${options.runtimeVersion}`)
  }

  lines.push(`Overall result: ${getCreepjsCheckOverallResult(report)}`)
  lines.push(`Explicit checks passed: ${report.passedCount}/${report.explicitCheckCount}`)
  lines.push(`Failed: ${report.failedCount}`)
  lines.push(`Info: ${report.infoCount}`)

  for (const section of report.sections) {
    const sectionCounts = getCreepjsSectionCounts(section)

    lines.push('')
    lines.push(
      `${section.name} (${sectionCounts.passedCount} passed, ${sectionCounts.failedCount} failed, ${sectionCounts.infoCount} info)`,
    )

    for (const row of section.rows) {
      lines.push(`${formatStatusLabel(row.status)} | ${row.label}: ${row.value}`)
    }
  }

  return lines.join('\n')
}
