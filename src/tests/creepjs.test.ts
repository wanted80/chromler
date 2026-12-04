import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  DEFAULT_CREEPJS_CHECK_TARGETS,
  DEFAULT_CREEPJS_URL,
  extractCreepjsCheckReportFromPages,
  formatCreepjsCheckReport,
  getCreepjsCheckReportJson,
  getCreepjsCheckTargetKey,
  hasCreepjsFailures,
  type CreepjsCheckPageHtml,
  type CreepjsCheckTargetKey,
} from '../internal/creepjs.ts'

const TARGET_URLS = Object.fromEntries(
  DEFAULT_CREEPJS_CHECK_TARGETS.map((target) => [target.key, target.url]),
) as Record<CreepjsCheckTargetKey, string>

const SAMPLE_CREEPJS_PAGES: readonly CreepjsCheckPageHtml[] = [
  {
    url: TARGET_URLS.dashboard,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div class="fingerprint-header-container">
        <div class="fingerprint-header">
          <div class="ellipsis-all">FP ID: <span>a</span><span>b</span><span>c</span><span>1</span><span>2</span><span>3</span></div>
        </div>
      </div>
      <div id="fuzzy-fingerprint">
        <div class="fuzzy-fp">Fuzzy: <span class="unblurred">fff000111222</span></div>
      </div>
      <div class="relative col-six">
        <strong>Timezone</strong><span class="hash">11111111</span>
        <div class="block-text">America/New_York<br>-240</div>
      </div>
      <div class="relative col-six">
        <strong>Headless</strong><span class="hash">22222222</span>
        <div>chromium: true</div>
        <div class="headless-rating">44% headless: low</div>
      </div>
      <div class="relative col-six">
        <strong>Resistance</strong><span class="hash">33333333</span>
        <div>privacy: disabled</div>
      </div>
      <div class="relative col-six">
        <strong>WebGL</strong><span class="hash">33333333</span>
        <div>gpu: Apple GPU</div>
      </div>
      <div class="relative col-six">
        <strong>Status</strong><span class="hash">44444444</span>
        <div>network: 4g memory: 8GB</div>
      </div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.workers,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div class="flex-grid relative">
        <div style="background: none">
          <strong>Window</strong>
          <div>platform: Win32</div>
          <div>gpu: NVIDIA</div>
          <div>tz: America/Toronto</div>
        </div>
      </div>
      <div class="flex-grid relative">
        <div class="col-four" style="background: #ca656e2b">
          <strong>Dedicated</strong>
          <div class="worker">
            <div>platform: <span style="background: #ca656eb8; color: #fff;">Linux x86_64</span></div>
            <div>gpu: <span style="background: #ca656eb8; color: #fff;">SwiftShader</span></div>
          </div>
        </div>
        <div class="col-four">
          <strong>Shared</strong>
          <div class="worker">
            <div>platform: Win32</div>
            <div>gpu: NVIDIA</div>
          </div>
        </div>
      </div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.iframes,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <table>
        <tbody>
          <tr><td>window</td><td>Chrome 148</td></tr>
          <tr><td>dead</td><td class="undefined">undefined</td></tr>
        </tbody>
      </table>
      <div class="test-output">
        <span class="pass">✔ passed</span>
      </div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.fonts,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div class="col-six relative">
        <strong>FontFaceSet</strong>
        <div class="relative">check: unsupported <span class="aside-note">0/2927</span></div>
      </div>
      <div class="col-six relative">
        <strong>TextMetrics</strong>
        <div class="relative">combined: abc123 <span class="aside-note">6/485</span></div>
      </div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.timezone,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div><span class="pass">✔</span>system health: functional</div>
      <div><span class="pass">✔</span>reported location: America/New_York</div>
      <div><span class="warn">⚠</span>reduced timer precision: unknown</div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.window,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div>
        <div>reported user agent: Chrome 148</div>
        <div class="block-text">new (9d97a3dc)</div>
      </div>
    </div>
  </body>
</html>`,
  },
  {
    url: TARGET_URLS.screen,
    html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div class="col-six relative">
        <div>@media device: <span class="fake">failed</span></div>
        <div>screen: <span class="bold-fail">1</span><span class="bold-fail">4</span>40 x 900</div>
        <div>devicePixelRatio: 1</div>
      </div>
    </div>
  </body>
</html>`,
  },
]

await test('getCreepjsCheckTargetKey recognizes supported CreepJS page URLs', () => {
  assert.equal(getCreepjsCheckTargetKey(DEFAULT_CREEPJS_URL), 'dashboard')
  assert.equal(getCreepjsCheckTargetKey(TARGET_URLS.screen), 'screen')
  assert.equal(getCreepjsCheckTargetKey('https://example.com/creepjs/tests/screen.html'), null)
  assert.equal(getCreepjsCheckTargetKey('https://example.com/not-creepjs'), null)
})

await test('extractCreepjsCheckReportFromPages parses dashboard summaries and linked test results', () => {
  const report = extractCreepjsCheckReportFromPages(SAMPLE_CREEPJS_PAGES)

  assert.equal(report.explicitCheckCount, 7)
  assert.equal(report.passedCount, 4)
  assert.equal(report.failedCount, 3)
  assert.equal(report.infoCount, 15)
  assert.equal(report.totalCount, 22)
  assert.deepEqual(
    report.sections.map((section) => section.name),
    ['Main dashboard', 'Workers', 'Iframes', 'Fonts', 'Timezone', 'Window Version', 'Screen'],
  )
  assert.deepEqual(report.sections[0]?.rows[0], {
    label: 'FP ID',
    status: 'info',
    value: 'abc123',
  })
  assert.deepEqual(report.sections[1]?.rows[1], {
    label: 'Dedicated',
    status: 'failed',
    value: '2 highlighted mismatch(es): platform, gpu',
  })
  assert.deepEqual(report.sections[2]?.rows[0], {
    label: 'Iframe consistency',
    status: 'passed',
    value: 'passed',
  })
  assert.deepEqual(report.sections[6]?.rows[0], {
    label: '@media device',
    status: 'failed',
    value: 'failed',
  })
})

await test('formatCreepjsCheckReport prints a readable CLI summary', () => {
  const report = extractCreepjsCheckReportFromPages(SAMPLE_CREEPJS_PAGES)
  const output = formatCreepjsCheckReport(report, {
    runtimeVersion: '3.1.0 (Chromium 148.0.7778.178)',
    url: DEFAULT_CREEPJS_URL,
  })

  assert.match(output, /^CreepJS check/m)
  assert.match(output, /CLI \/ runtime browser: 3\.1\.0 \(Chromium 148\.0\.7778\.178\)/)
  assert.match(output, /Overall result: INCOMPLETE/)
  assert.match(output, /Explicit checks passed: 4\/7/)
  assert.match(output, /Workers \(1 passed, 1 failed, 1 info\)/)
  assert.match(output, /FAIL \| Dedicated: 2 highlighted mismatch\(es\): platform, gpu/)
})

await test('extractCreepjsCheckReportFromPages marks incomplete dashboard values as failures', () => {
  const report = extractCreepjsCheckReportFromPages([
    {
      url: TARGET_URLS.dashboard,
      html: `<!doctype html>
<html>
  <body>
    <div id="fingerprint-data">
      <div class="fingerprint-header"><div class="ellipsis-all">FP ID: Computing...</div></div>
      <div id="fuzzy-fingerprint"><div class="fuzzy-fp">Fuzzy: 0000000000000000</div></div>
      <div class="relative col-six"><strong>Headless</strong><div>chromium:</div></div>
      <div class="relative col-six"><strong>Resistance</strong><div>privacy:</div></div>
      <div class="relative col-six"><strong>WebGL</strong><div>params (0):</div></div>
      <div class="relative col-six"><strong>Status</strong><div>network:</div></div>
    </div>
  </body>
</html>`,
    },
  ])

  assert.equal(report.failedCount, 6)
  assert.equal(hasCreepjsFailures(report), true)
  assert.deepEqual(
    report.sections[0]?.rows.map((row) => row.status),
    ['failed', 'failed', 'failed', 'failed', 'failed', 'failed'],
  )
})

await test('getCreepjsCheckReportJson returns a machine-readable report shape', () => {
  const report = extractCreepjsCheckReportFromPages(SAMPLE_CREEPJS_PAGES)
  const jsonReport = getCreepjsCheckReportJson(report, {
    runtimeVersion: '3.1.0 (Chromium 148.0.7778.178)',
    url: DEFAULT_CREEPJS_URL,
  })

  assert.equal(jsonReport.overallResult, 'INCOMPLETE')
  assert.equal(jsonReport.explicitCheckCount, 7)
  assert.equal(jsonReport.passedCount, 4)
  assert.equal(jsonReport.failedCount, 3)
  assert.equal(jsonReport.infoCount, 15)
  assert.equal(jsonReport.totalCount, 22)
  assert.equal(jsonReport.url, DEFAULT_CREEPJS_URL)
  assert.equal(jsonReport.runtimeVersion, '3.1.0 (Chromium 148.0.7778.178)')
  assert.deepEqual(jsonReport.sections[0], {
    explicitCheckCount: 0,
    failedCount: 0,
    infoCount: 7,
    kind: 'dashboard',
    name: 'Main dashboard',
    passedCount: 0,
    rows: [
      {
        label: 'FP ID',
        status: 'info',
        value: 'abc123',
      },
      {
        label: 'Fuzzy fingerprint',
        status: 'info',
        value: 'fff000111222',
      },
      {
        label: 'Headless',
        status: 'info',
        value: 'chromium: true | 44% headless: low',
      },
      {
        label: 'Resistance',
        status: 'info',
        value: 'privacy: disabled',
      },
      {
        label: 'WebGL',
        status: 'info',
        value: 'gpu: Apple GPU',
      },
      {
        label: 'Status',
        status: 'info',
        value: 'network: 4g memory: 8GB',
      },
      {
        label: 'Timezone',
        status: 'info',
        value: 'America/New_York -240',
      },
    ],
    totalCount: 7,
    url: TARGET_URLS.dashboard,
  })
})

await test('incomplete CreepJS results remain unsuccessful after visible failures are corrected', () => {
  const report = extractCreepjsCheckReportFromPages(SAMPLE_CREEPJS_PAGES)

  assert.equal(hasCreepjsFailures(report), true)
  const corrected = extractCreepjsCheckReportFromPages(
    SAMPLE_CREEPJS_PAGES.map((page) => {
      if (page.url === TARGET_URLS.screen) {
        return {
          url: page.url,
          html: page.html
            .replaceAll('class="fake">failed', '>passed')
            .replaceAll('class="bold-fail"', 'class="not-failed"'),
        }
      }
      if (page.url === TARGET_URLS.workers) {
        return {
          url: page.url,
          html: page.html.replaceAll('#ca656e2b', '#2da5681a').replaceAll('#ca656eb8', '#2da568'),
        }
      }
      return page
    }),
  )
  assert.equal(corrected.failedCount, 0)
  assert.equal(getCreepjsCheckReportJson(corrected).overallResult, 'INCOMPLETE')
  assert.equal(hasCreepjsFailures(corrected), true)
})

await test('extractCreepjsCheckReportFromPages rejects unrelated html', () => {
  assert.throws(
    () =>
      extractCreepjsCheckReportFromPages([
        {
          html: '<!doctype html><html><body><h1>No checks here</h1></body></html>',
          url: 'https://example.com/not-creepjs',
        },
      ]),
    /Could not extract any visible CreepJS checks/,
  )
})
