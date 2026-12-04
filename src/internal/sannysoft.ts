export type SannysoftCheckStatus = 'failed' | 'passed' | 'unknown'

export type SannysoftCheckRow = {
  label: string
  status: SannysoftCheckStatus
  value: string
}

export type SannysoftCheckSection = {
  name: string
  rows: SannysoftCheckRow[]
}

export type SannysoftCheckReport = {
  failedCount: number
  passedCount: number
  sections: SannysoftCheckSection[]
  totalCount: number
  unknownCount: number
}

export type SannysoftCheckOverallResult = 'FAIL' | 'PASS' | 'INCOMPLETE'

export type SannysoftCheckJsonSection = {
  failedCount: number
  name: string
  passedCount: number
  rows: SannysoftCheckRow[]
  totalCount: number
  unknownCount: number
}

export type SannysoftCheckJsonReport = {
  complete: boolean
  failedCount: number
  overallResult: SannysoftCheckOverallResult
  passedCount: number
  runtimeVersion?: string
  sections: SannysoftCheckJsonSection[]
  totalCount: number
  unknownCount: number
  url?: string
}

export type SannysoftCheckReportFormatOptions = {
  runtimeVersion?: string
  url?: string
}

type SannysoftHtmlCell = {
  attributes: string
  text: string
}

const DEFAULT_SANNYSOFT_SECTION_NAMES = ['Intoli visible checks', 'Fingerprint Scanner checks']
// Complete coverage of the repository's recorded 31-check baseline, not a partial table.
const REQUIRED_SANNYSOFT_CHECKS = [
  'User Agent',
  'WebDriver',
  'WebDriver Advanced',
  'Chrome',
  'Permissions',
  'Plugins Length',
  'Plugins is of type PluginArray',
  'Languages',
  'WebGL Vendor',
  'WebGL Renderer',
  'Broken Image Dimensions',
  'PHANTOM_UA',
  'PHANTOM_PROPERTIES',
  'PHANTOM_ETSL',
  'PHANTOM_LANGUAGE',
  'PHANTOM_WEBSOCKET',
  'MQ_SCREEN',
  'PHANTOM_OVERFLOW',
  'PHANTOM_WINDOW_HEIGHT',
  'HEADCHR_UA',
  'HEADCHR_CHROME_OBJ',
  'HEADCHR_PERMISSIONS',
  'HEADCHR_PLUGINS',
  'HEADCHR_IFRAME',
  'CHR_DEBUG_TOOLS',
  'SELENIUM_DRIVER',
  'CHR_BATTERY',
  'CHR_MEMORY',
  'TRANSPARENT_PIXEL',
  'SEQUENTUM',
  'VIDEO_CODECS',
]
const checkLabel = (label: string) =>
  label
    .replace(/\s*\((?:old|new)\)/gi, '')
    .trim()
    .toLowerCase()
const HEADING_PATTERN = /<h[1-6]\b[^>]*>([\s\S]*?)<\/h[1-6]>/gi
const TABLE_PATTERN = /<table\b[^>]*>[\s\S]*?<\/table>/gi
const TABLE_ROW_PATTERN = /<tr\b[^>]*>([\s\S]*?)<\/tr>/gi
const TABLE_CELL_PATTERN = /<t[dh]\b([^>]*)>([\s\S]*?)<\/t[dh]>/gi

export const DEFAULT_SANNYSOFT_TIMEOUT_MS = 90000
export const DEFAULT_SANNYSOFT_URL = 'https://bot.sannysoft.com/'

function normalizeWhitespace(value: string): string {
  return value.replace(/\s+/g, ' ').trim()
}

function decodeHtmlEntities(value: string): string {
  let decodedValue = value
    .replace(/&nbsp;/gi, ' ')
    .replace(/&amp;/gi, '&')
    .replace(/&lt;/gi, '<')
    .replace(/&gt;/gi, '>')
    .replace(/&quot;/gi, '"')
    .replace(/(?:&#39;|&apos;)/gi, "'")

  decodedValue = decodedValue.replace(/&#(\d+);/g, (_match, codePointValue: string) => {
    return String.fromCodePoint(Number.parseInt(codePointValue, 10))
  })

  decodedValue = decodedValue.replace(/&#x([\da-f]+);/gi, (_match, codePointValue: string) => {
    return String.fromCodePoint(Number.parseInt(codePointValue, 16))
  })

  return decodedValue
}

function stripHtml(value: string): string {
  return normalizeWhitespace(
    decodeHtmlEntities(
      value
        .replace(/<script\b[^>]*>[\s\S]*?<\/script>/gi, ' ')
        .replace(/<style\b[^>]*>[\s\S]*?<\/style>/gi, ' ')
        .replace(/<br\s*\/?>/gi, ' ')
        .replace(/<\/pre>/gi, ' ')
        .replace(/<[^>]+>/g, ' '),
    ),
  )
}

function extractLastHeading(value: string): string | null {
  const headingMatches = [...value.matchAll(HEADING_PATTERN)]
  const lastHeadingMatch = headingMatches.at(-1)

  if (!lastHeadingMatch) {
    return null
  }

  const heading = stripHtml(lastHeadingMatch[1] ?? '')
  return heading || null
}

function extractCellsFromTableRowHtml(value: string): SannysoftHtmlCell[] {
  return [...value.matchAll(TABLE_CELL_PATTERN)].map((cellMatch) => ({
    attributes: cellMatch[1] ?? '',
    text: stripHtml(cellMatch[2] ?? ''),
  }))
}

function inferSannysoftCheckStatus(cell: SannysoftHtmlCell): SannysoftCheckStatus {
  const attributes = cell.attributes.toLowerCase()
  const text = cell.text.toLowerCase()

  if (attributes.includes('failed')) {
    return 'failed'
  }

  if (attributes.includes('passed')) {
    return 'passed'
  }

  if (/\bfailed\b/.test(text)) {
    return 'failed'
  }

  if (/\bpassed\b/.test(text) || text === 'ok') {
    return 'passed'
  }

  return 'unknown'
}

function extractRowsFromTableHtml(value: string): SannysoftCheckRow[] {
  const rows: SannysoftCheckRow[] = []

  for (const rowMatch of value.matchAll(TABLE_ROW_PATTERN)) {
    const cells = extractCellsFromTableRowHtml(rowMatch[1] ?? '')

    if (cells.length < 2) {
      continue
    }

    const label = cells[0]?.text ?? ''
    const statusCell = cells.slice(1).find((cell) => /(passed|failed|result)/i.test(cell.attributes)) ?? cells[1]
    const resultValue = statusCell?.text ?? ''
    const status = inferSannysoftCheckStatus(statusCell)

    if (!label || (status === 'unknown' && !/\bresult\b/i.test(statusCell.attributes))) {
      continue
    }

    rows.push({
      label,
      status,
      value: resultValue || 'pending',
    })
  }

  return rows
}

function getSannysoftSectionCounts(section: SannysoftCheckSection): {
  failedCount: number
  passedCount: number
  totalCount: number
  unknownCount: number
} {
  return section.rows.reduce(
    (counts, row) => {
      if (row.status === 'passed') {
        counts.passedCount += 1
      } else if (row.status === 'failed') {
        counts.failedCount += 1
      } else {
        counts.unknownCount += 1
      }

      return counts
    },
    {
      failedCount: 0,
      passedCount: 0,
      totalCount: section.rows.length,
      unknownCount: 0,
    },
  )
}

export function extractSannysoftCheckReportFromHtml(html: string): SannysoftCheckReport {
  const sections: SannysoftCheckSection[] = []
  let previousTableEnd = 0

  for (const tableMatch of html.matchAll(TABLE_PATTERN)) {
    const fullTableHtml = tableMatch[0] ?? ''
    const tableIndex = tableMatch.index ?? 0

    if (!/class\s*=\s*["'][^"']*\b(?:passed|failed|result)\b[^"']*["']/i.test(fullTableHtml)) {
      previousTableEnd = tableIndex + fullTableHtml.length
      continue
    }

    const rows = extractRowsFromTableHtml(fullTableHtml)
    const contextBeforeTable = html.slice(previousTableEnd, tableIndex)
    previousTableEnd = tableIndex + fullTableHtml.length

    if (rows.length === 0) {
      continue
    }

    const fallbackSectionName = DEFAULT_SANNYSOFT_SECTION_NAMES[sections.length] ?? `Section ${sections.length + 1}`
    sections.push({
      name: extractLastHeading(contextBeforeTable) ?? fallbackSectionName,
      rows,
    })
  }

  const counts = sections.reduce(
    (currentCounts, section) => {
      const sectionCounts = getSannysoftSectionCounts(section)
      currentCounts.failedCount += sectionCounts.failedCount
      currentCounts.passedCount += sectionCounts.passedCount
      currentCounts.totalCount += section.rows.length
      currentCounts.unknownCount += sectionCounts.unknownCount
      return currentCounts
    },
    {
      failedCount: 0,
      passedCount: 0,
      totalCount: 0,
      unknownCount: 0,
    },
  )

  if (counts.totalCount === 0) {
    throw new Error('Could not extract any visible Sannysoft checks from the crawled HTML')
  }

  return {
    ...counts,
    sections,
  }
}

export function hasSannysoftFailures(report: SannysoftCheckReport): boolean {
  return getSannysoftCheckOverallResult(report) !== 'PASS'
}

function isSannysoftComplete(report: SannysoftCheckReport): boolean {
  const labels = new Set(report.sections.flatMap((section) => section.rows.map((row) => checkLabel(row.label))))
  return !(
    !REQUIRED_SANNYSOFT_CHECKS.every((label) => labels.has(checkLabel(label))) ||
    report.unknownCount > 0 ||
    report.sections.length < 2 ||
    report.totalCount === 0 ||
    report.sections.some(
      (section) =>
        !section.rows.length ||
        section.rows.some((row) => !row.value.trim() || /pending|computing|unparsed/i.test(row.value)),
    )
  )
}

export function getSannysoftCheckOverallResult(report: SannysoftCheckReport): SannysoftCheckOverallResult {
  if (!isSannysoftComplete(report)) return 'INCOMPLETE'
  return report.failedCount > 0 ? 'FAIL' : 'PASS'
}

export function getSannysoftCheckReportJson(
  report: SannysoftCheckReport,
  options: SannysoftCheckReportFormatOptions = {},
): SannysoftCheckJsonReport {
  return {
    complete: isSannysoftComplete(report),
    failedCount: report.failedCount,
    overallResult: getSannysoftCheckOverallResult(report),
    passedCount: report.passedCount,
    runtimeVersion: options.runtimeVersion,
    sections: report.sections.map((section) => {
      const sectionCounts = getSannysoftSectionCounts(section)

      return {
        failedCount: sectionCounts.failedCount,
        name: section.name,
        passedCount: sectionCounts.passedCount,
        rows: section.rows,
        totalCount: sectionCounts.totalCount,
        unknownCount: sectionCounts.unknownCount,
      }
    }),
    totalCount: report.totalCount,
    unknownCount: report.unknownCount,
    url: options.url,
  }
}

function formatStatusLabel(status: SannysoftCheckStatus): string {
  switch (status) {
    case 'failed':
      return 'FAIL'
    case 'passed':
      return 'PASS'
    default:
      return 'INFO'
  }
}

export function formatSannysoftCheckReport(
  report: SannysoftCheckReport,
  options: SannysoftCheckReportFormatOptions = {},
): string {
  const lines = ['Sannysoft check']

  if (options.url) {
    lines.push(`URL: ${options.url}`)
  }

  if (options.runtimeVersion) {
    lines.push(`CLI / runtime browser: ${options.runtimeVersion}`)
  }

  lines.push(`Overall result: ${getSannysoftCheckOverallResult(report)}`)
  lines.push(`Passed: ${report.passedCount}/${report.totalCount}`)
  lines.push(`Failed: ${report.failedCount}`)
  lines.push(`Unknown: ${report.unknownCount}`)

  for (const section of report.sections) {
    const sectionCounts = getSannysoftSectionCounts(section)

    lines.push('')
    lines.push(
      `${section.name} (${sectionCounts.passedCount}/${sectionCounts.totalCount} passed, ${sectionCounts.failedCount} failed, ${sectionCounts.unknownCount} unknown)`,
    )

    for (const row of section.rows) {
      lines.push(`${formatStatusLabel(row.status)} | ${row.label}: ${row.value}`)
    }
  }

  return lines.join('\n')
}
