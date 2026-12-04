import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  DEFAULT_SANNYSOFT_URL,
  extractSannysoftCheckReportFromHtml,
  formatSannysoftCheckReport,
  getSannysoftCheckReportJson,
  hasSannysoftFailures,
} from '../internal/sannysoft.ts'

const SAMPLE_SANNYSOFT_HTML = `<!doctype html>
<html>
  <body>
    <h2>Intoli visible checks</h2>
    <table>
      <tr>
        <td>WebDriver <span class="age">(New)</span></td>
        <td class="result passed" id="webdriver-result">missing (passed)</td>
      </tr>
      <tr>
        <td>Permissions <span class="age">(New)</span></td>
        <td class="result passed" id="permissions-result">prompt</td>
      </tr>
    </table>

    <h2>Fingerprint Scanner checks</h2>
    <table id="fp2">
      <tr>
        <td>HEADCHR_PLUGINS</td>
        <td class="passed">ok</td>
        <td><pre>{}</pre></td>
      </tr>
      <tr>
        <td>HEADCHR_IFRAME</td>
        <td class="failed">failed</td>
        <td><pre>{}</pre></td>
      </tr>
    </table>
  </body>
</html>`

await test('extractSannysoftCheckReportFromHtml parses visible Sannysoft-style results', () => {
  const report = extractSannysoftCheckReportFromHtml(SAMPLE_SANNYSOFT_HTML)

  assert.equal(report.totalCount, 4)
  assert.equal(report.passedCount, 3)
  assert.equal(report.failedCount, 1)
  assert.equal(report.unknownCount, 0)
  assert.deepEqual(
    report.sections.map((section) => section.name),
    ['Intoli visible checks', 'Fingerprint Scanner checks'],
  )
  assert.deepEqual(report.sections[0]?.rows[0], {
    label: 'WebDriver (New)',
    status: 'passed',
    value: 'missing (passed)',
  })
  assert.deepEqual(report.sections[1]?.rows[1], {
    label: 'HEADCHR_IFRAME',
    status: 'failed',
    value: 'failed',
  })
})

await test('formatSannysoftCheckReport prints a readable CLI summary', () => {
  const report = extractSannysoftCheckReportFromHtml(SAMPLE_SANNYSOFT_HTML)
  const output = formatSannysoftCheckReport(report, {
    runtimeVersion: '2.0.0 (Chromium 148.0.7778.178)',
    url: DEFAULT_SANNYSOFT_URL,
  })

  assert.match(output, /^Sannysoft check/m)
  assert.match(output, /CLI \/ runtime browser: 2\.0\.0 \(Chromium 148\.0\.7778\.178\)/)
  assert.match(output, /Overall result: INCOMPLETE/)
  assert.match(output, /Passed: 3\/4/)
  assert.match(output, /FAIL \| HEADCHR_IFRAME: failed/)
})

await test('getSannysoftCheckReportJson returns a machine-readable report shape', () => {
  const report = extractSannysoftCheckReportFromHtml(SAMPLE_SANNYSOFT_HTML)
  const jsonReport = getSannysoftCheckReportJson(report, {
    runtimeVersion: '2.0.0 (Chromium 148.0.7778.178)',
    url: DEFAULT_SANNYSOFT_URL,
  })

  assert.equal(jsonReport.overallResult, 'INCOMPLETE')
  assert.equal(jsonReport.passedCount, 3)
  assert.equal(jsonReport.failedCount, 1)
  assert.equal(jsonReport.totalCount, 4)
  assert.equal(jsonReport.url, DEFAULT_SANNYSOFT_URL)
  assert.equal(jsonReport.runtimeVersion, '2.0.0 (Chromium 148.0.7778.178)')
  assert.deepEqual(jsonReport.sections[0], {
    failedCount: 0,
    name: 'Intoli visible checks',
    passedCount: 2,
    rows: [
      {
        label: 'WebDriver (New)',
        status: 'passed',
        value: 'missing (passed)',
      },
      {
        label: 'Permissions (New)',
        status: 'passed',
        value: 'prompt',
      },
    ],
    totalCount: 2,
    unknownCount: 0,
  })
})

await test('incomplete Sannysoft coverage remains unsuccessful after visible failures are corrected', () => {
  const report = extractSannysoftCheckReportFromHtml(SAMPLE_SANNYSOFT_HTML)

  assert.equal(hasSannysoftFailures(report), true)
  const corrected = extractSannysoftCheckReportFromHtml(
    SAMPLE_SANNYSOFT_HTML.replace('class="failed">failed', 'class="passed">ok'),
  )
  assert.equal(corrected.failedCount, 0)
  assert.equal(getSannysoftCheckReportJson(corrected).overallResult, 'INCOMPLETE')
  assert.equal(hasSannysoftFailures(corrected), true)
})

await test('extractSannysoftCheckReportFromHtml rejects unrelated html', () => {
  assert.throws(
    () => extractSannysoftCheckReportFromHtml('<!doctype html><html><body><h1>No checks here</h1></body></html>'),
    /Could not extract any visible Sannysoft checks/,
  )
})

await test('pending Sannysoft results are retained and cannot produce a false pass', () => {
  const report = extractSannysoftCheckReportFromHtml(
    '<table><tr><td>Finished</td><td class="result passed">passed</td></tr>' +
      '<tr><td>Still running</td><td class="result"></td></tr></table>',
  )
  assert.equal(report.passedCount, 1)
  assert.equal(report.unknownCount, 1)
  assert.equal(report.totalCount, 2)
  assert.equal(getSannysoftCheckReportJson(report).overallResult, 'INCOMPLETE')
})
