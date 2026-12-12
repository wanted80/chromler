import { type CrawlResult } from '../chromler.ts'
import { sanitizedUrl } from '../diagnostics.ts'
import { type RuntimeConfig, isPublicHttpsOrigin } from '../runtime-config.ts'
import { WorkerError } from '../worker-policy.ts'
import { type createWorker } from '../worker.ts'
import {
  DEFAULT_CREEPJS_CHECK_TARGETS,
  extractCreepjsCheckReportFromPages,
  getCreepjsCheckReportJson,
} from './creepjs.ts'
import { DEFAULT_SANNYSOFT_URL, extractSannysoftCheckReportFromHtml, getSannysoftCheckReportJson } from './sannysoft.ts'
import { waitForCreepjsPageReady } from './readiness.ts'

export async function runBrowserDiagnostic(
  command: 'creepjs' | 'sannysoft',
  approved: unknown,
  worker: Pick<Awaited<ReturnType<typeof createWorker>>, 'submit' | 'browserStatus'>,
  config: RuntimeConfig,
  external?: AbortSignal,
) {
  const urls =
    command === 'creepjs' ? DEFAULT_CREEPJS_CHECK_TARGETS.map((target) => target.url) : [DEFAULT_SANNYSOFT_URL]
  if (
    !Array.isArray(approved) ||
    !approved.every(isPublicHttpsOrigin) ||
    urls.some((url) => !approved.includes(new URL(url).origin))
  )
    throw new WorkerError(
      'DIAGNOSTIC_AUTHORIZATION_REQUIRED',
      'Supply --authorized-origin for each permitted diagnostic origin after reviewing its automation policy',
      400,
    )
  const timeoutMs = command === 'creepjs' ? config.debug.creepjsTimeoutMs : config.debug.sannysoftTimeoutMs
  const signal = AbortSignal.any([
    AbortSignal.timeout(config.chromler.crawlDeadlineMs),
    ...(external ? [external] : []),
  ])
  const results: CrawlResult[] = []
  const observations = () =>
    results.map((result) => ({
      url: sanitizedUrl(result.finalUrl),
      browser: result.browserRuntimeInfo,
      profile: result.browserFingerprintProfile.id,
    }))
  try {
    for (const url of urls) {
      signal.throwIfAborted()
      results.push(
        await worker.submit(
          {
            url,
            timeoutMs,
            allowedOrigins: new Set(approved),
            extraBlockStatuses: new Set(),
            onPageReady:
              command === 'creepjs' ? (page, target) => waitForCreepjsPageReady(page, target, timeoutMs) : undefined,
          },
          signal,
        ),
      )
    }
    const runtime = results[0].browserRuntimeInfo
    const consistent = results.every(
      (result) =>
        result.browserRuntimeInfo.versionString === runtime.versionString &&
        result.browserFingerprintProfile.id === results[0].browserFingerprintProfile.id,
    )
    const report =
      command === 'creepjs'
        ? getCreepjsCheckReportJson(
            extractCreepjsCheckReportFromPages(
              results.map((result) => ({ html: result.content, url: result.targetUrl })),
            ),
            { runtimeVersion: runtime.versionString },
          )
        : getSannysoftCheckReportJson(extractSannysoftCheckReportFromHtml(results[0].content), {
            runtimeVersion: runtime.versionString,
          })
    return {
      ...report,
      ...(consistent ? {} : { overallResult: 'INCOMPLETE', complete: false, error: 'DIAGNOSTIC_BROWSER_CHANGED' }),
      browser: runtime,
      profile: results[0].browserFingerprintProfile.id,
      observations: observations(),
    }
  } catch (error) {
    let partial: unknown = null
    if (results.length) {
      try {
        partial =
          command === 'creepjs'
            ? getCreepjsCheckReportJson(
                extractCreepjsCheckReportFromPages(
                  results.map((result) => ({ html: result.content, url: result.targetUrl })),
                ),
              )
            : getSannysoftCheckReportJson(extractSannysoftCheckReportFromHtml(results[0].content))
      } catch {
        partial = { unparsed: true }
      }
    }
    return {
      overallResult: 'INCOMPLETE',
      complete: false,
      completedPages: results.length,
      browser: results.at(-1)?.browserRuntimeInfo ?? null,
      profile: results.at(-1)?.browserFingerprintProfile.id ?? null,
      observations: observations(),
      partial,
      activeBrowser: worker.browserStatus(),
      error: error instanceof WorkerError ? error.code : 'DIAGNOSTIC_INCOMPLETE',
    }
  }
}
