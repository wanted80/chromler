// Package diagnostic evaluates operator-authorized reports via the worker's
// normal coordinator. It does not own a browser or an HTTP client.
package diagnostic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

const (
	creepOrigin = "https://abrahamjuliot.github.io"
	sannyOrigin = "https://bot.sannysoft.com"
)

type check struct {
	key, name string
	required  []string
	ready     string
}

func (p check) url() string {
	switch p.key {
	case "sannysoft":
		return sannyOrigin + "/"
	case "dashboard":
		return creepOrigin + "/creepjs/"
	default:
		return creepOrigin + "/creepjs/tests/" + p.key + ".html"
	}
}

func containsAll(labels ...string) string {
	return `(()=>{const t=(document.querySelector("#fingerprint-data")?.textContent||"").toLowerCase();return ["` + strings.Join(labels, `","`) + `"].every(s=>t.includes(s.toLowerCase()))})()`
}

// Some measurements settle after the page displays its first verdict. Allow
// two seconds after DOMContentLoaded for those fields only. An absent value
// stays incomplete in the report and must not prevent the next page loading.
const settleWindow = `const settled=()=>{
 const nav=performance.getEntriesByType("navigation")[0]
 return performance.now()-(nav?.domContentLoadedEventEnd||0)>=2000
}`

const timezoneReady = `(()=>{
 ` + settleWindow + `
 const d=document.getElementById("fingerprint-data")
 if(!d?.querySelector(".pass,.fail,.warn,.erratic"))return false
 if(settled())return true
 const text=d.innerText
 return /now epoch time:\s*\d{12,13}\b/i.test(text)&&/utc ISO time:\s*\d{4}-\d\d-\d\dT/i.test(text)
})()`

const dashboardReady = `(()=>{
 ` + settleWindow + `
 const d=document.getElementById("fingerprint-data")
 if(!d)return false
 const meaningful=value=>{
  const text=(value||"").trim()
  return text&&!/computing/i.test(text)&&!/^0+$/.test(text.replace(/[^0-9a-f]/gi,""))&&!/:$/.test(text)
 }
 const value=(selector,pattern)=>meaningful(document.querySelector(selector)?.textContent?.replace(pattern,""))
 const headings=Array.from(d.querySelectorAll("strong"))
 return value("#fingerprint-data .fingerprint-header .ellipsis-all",/^FP ID:\s*/i)&&
 value("#fuzzy-fingerprint .fuzzy-fp",/^Fuzzy:\s*/i)&&
 ["Headless","Resistance","WebGL","Status"].every(label=>{
 const el=headings.find(node=>node.textContent.trim()===label)
 const box=el?.closest(".relative,.col-six,.col-four,.col-twelve")||el?.parentElement
 const text=box?.textContent?.replace(label,"").trim()
 // A final Status card can report an empty network field. Preserve it for
 // the parser instead of ending the run before the six other pages.
 if(label==="Status")return Boolean(text&&!/computing|pending/i.test(text)&&
  (settled()||/network:[ \t]*\S/i.test(box.innerText)))
 return meaningful(text)
 })
})()`

var creepPages = []check{
	{"dashboard", "Main dashboard", []string{"FP ID", "Fuzzy fingerprint", "Headless", "Resistance", "WebGL", "Status"}, dashboardReady},
	{"workers", "Workers", []string{"Window", "Dedicated", "Shared", "Service"}, containsAll("Window compared to WorkerGlobalScope", "Dedicated", "Shared", "Service")},
	{"iframes", "Iframes", []string{"Iframe consistency", "Contexts inspected"}, `Boolean(document.querySelector("#fingerprint-data .test-output .pass, #fingerprint-data .test-output .fail"))`},
	{"fonts", "Fonts", []string{"FontFaceSet", "TextMetrics"}, containsAll("FontFaceSet", "TextMetrics", "Lengths")},
	{"timezone", "Timezone", []string{"system health", "reported location"}, timezoneReady},
	{"window", "Window Version", []string{"reported user agent", "Our guess"}, containsAll("reported user agent:", "our guess:")},
	{"screen", "Screen", []string{"@media search", "devicePixelRatio", "orientation type"}, containsAll("@media search:", "devicePixelRatio:", "orientation type:")},
}

type row struct {
	Label  string `json:"label"`
	Status string `json:"status"`
	Value  string `json:"value"`
}

type section struct {
	check
	rows []row
}

func clean(s string) string { return strings.Join(strings.Fields(s), " ") }

func sanitized(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "[redacted]"
	}
	return "https://" + u.Host + "/…"
}

type submitFunc func(context.Context, model.Request, string) (model.Result, map[string]any, map[string]any, error)

// Run requires the caller to validate the syntax of every allowed origin.
// The fixed target's origin must be explicitly present before any submission.
func Run(ctx context.Context, cfg config.Config, command string, origins []string, submit submitFunc) (map[string]any, error) {
	pages, origin, timeout := creepPages, creepOrigin, cfg.Debug.CreepjsTimeoutMs
	switch command {
	case "sannysoft":
		pages = []check{{key: "sannysoft", ready: sannyReady}}
		origin, timeout = sannyOrigin, cfg.Debug.SannysoftTimeoutMs
	case "creepjs":
	default:
		return nil, errors.New("unknown diagnostic command")
	}
	if !slices.Contains(origins, origin) {
		return nil, &model.Error{Code: "DIAGNOSTIC_AUTHORIZATION_REQUIRED", Status: 400, Message: "Supply --authorized-origin for each permitted diagnostic origin after reviewing its automation policy"}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Chromler.CrawlDeadlineMs)*time.Millisecond)
	defer cancel()
	var sections []section
	var runtime map[string]any
	var id, version string
	changed := false
	observations := []map[string]any{}
	for i, p := range pages {
		started := time.Now()
		result, browser, profile, err := submit(ctx, model.Request{URL: p.url(), AllowedOrigins: origins, TimeoutMs: timeout}, p.ready)
		currentVersion, _ := browser["versionString"].(string)
		currentID, _ := profile["id"].(string)
		if i == 0 {
			runtime = browser
			version = currentVersion
			id = currentID
		}
		if version != currentVersion || id != currentID {
			changed = true
		}
		if err != nil {
			out := map[string]any{"complete": false, "overallResult": "INCOMPLETE", "completedPages": i, "observations": observations,
				"browser": runtime, "profile": id, "error": "DIAGNOSTIC_INCOMPLETE", "partial": nil, "failedPage": p.key, "events": result.ReportEvents, "elapsedMs": time.Since(started).Milliseconds()}
			var failure *model.Error
			if errors.As(err, &failure) {
				out["error"] = failure.Code
				out["phase"] = failure.Phase
				out["upstreamStatus"] = failure.UpstreamStatus
				out["retryAfterMs"] = failure.RetryAfterMs
				if failure.Code == "DIAGNOSTIC_NOT_READY" {
					sections = append(sections, readSections(bytes.NewReader(result.Content), p)...)
				}
			}
			if len(sections) > 0 || out["error"] == "DIAGNOSTIC_NOT_READY" {
				partial := report(sections, command)
				partial["complete"] = false
				partial["overallResult"] = "INCOMPLETE"
				out["partial"] = partial
			}
			return out, nil
		}
		observations = append(observations, map[string]any{"url": sanitized(result.FinalURL), "browser": browser, "profile": currentID, "events": result.ReportEvents, "elapsedMs": time.Since(started).Milliseconds()})
		sections = append(sections, readSections(bytes.NewReader(result.Content), p)...)
	}
	summary := report(sections, command)
	summary["runtimeVersion"] = version
	summary["browser"] = runtime
	summary["profile"] = id
	summary["observations"] = observations
	if changed || version == "" || id == "" {
		summary["complete"] = false
		summary["overallResult"] = "INCOMPLETE"
		summary["error"] = "DIAGNOSTIC_BROWSER_CHANGED"
	}
	return summary, nil
}

// Never score a partial document after a read failure. The missing section
// keeps the combined result incomplete.
func readSections(input io.Reader, page check) []section {
	doc, err := goquery.NewDocumentFromReader(input)
	if err != nil {
		return nil
	}
	doc.Find("script,style").Remove()
	doc.Find("br").ReplaceWithHtml(" ")
	if page.key == "sannysoft" {
		return sannyTables(doc)
	}
	return []section{{page, creepRows(doc, page.key)}}
}

type counts struct{ passed, failed, other int }

func (c counts) json(creep bool) map[string]any {
	result := map[string]any{"passedCount": c.passed, "failedCount": c.failed, "totalCount": c.passed + c.failed + c.other}
	if creep {
		result["explicitCheckCount"] = c.passed + c.failed
		result["infoCount"] = c.other
	} else {
		result["unknownCount"] = c.other
	}
	return result
}

var placeholder = regexp.MustCompile(`(?i)pending|computing|unparsed`)
var unavailable = regexp.MustCompile(`(?i)not available|not detected|unknown|:\s*(?:\||$)`)

func report(sections []section, command string) map[string]any {
	creep := command == "creepjs"
	total := counts{}
	complete := len(sections) >= 2
	if creep {
		complete = len(sections) == len(creepPages)
	}
	labels := map[string]bool{}
	missing := []string{}
	incomplete := []string{}
	failures := []string{}
	require := func(prefix string, required []string) {
		for _, label := range required {
			if !labels[normalizeLabel(label)] {
				missing = append(missing, prefix+label)
			}
		}
	}
	details := []map[string]any{}
	for _, s := range sections {
		count := counts{}
		if len(s.rows) == 0 {
			complete = false
		}
		if creep {
			clear(labels)
		}
		for _, r := range s.rows {
			labels[normalizeLabel(r.Label)] = true
			check := s.name + " / " + r.Label
			// A site can mark a row as passed even when it reports an unknown
			// value. Keep the original marker and explain the incomplete verdict.
			if r.Status == "unknown" || r.Value == "" || strings.EqualFold(r.Value, "unknown") ||
				placeholder.MatchString(r.Value) || creep && (unavailable.MatchString(r.Value) || s.key == "dashboard" && !meaningful(r.Value)) {
				incomplete = append(incomplete, check)
			}
			switch r.Status {
			case "passed":
				count.passed++
			case "failed":
				failures = append(failures, check)
				count.failed++
			case "info":
				count.other++
			default:
				count.other++
				complete = false
			}
		}
		total.passed += count.passed
		total.failed += count.failed
		total.other += count.other
		info := count.json(creep)
		info["name"] = s.name
		info["rows"] = s.rows
		if creep {
			info["kind"] = "test"
			if s.key == "dashboard" {
				info["kind"] = "dashboard"
			}
			info["url"] = s.url()
			require(s.name+" / ", s.required)
		}
		details = append(details, info)
	}
	if !creep {
		require("", checks)
	}
	complete = complete && len(missing) == 0 && len(incomplete) == 0 && total.passed+total.failed > 0
	out := total.json(creep)
	out["sections"] = details
	out["missingChecks"] = missing
	out["incompleteChecks"] = incomplete
	out["failedChecks"] = failures
	out["complete"] = complete
	out["overallResult"] = "INCOMPLETE"
	if complete {
		out["overallResult"] = "PASS"
		if total.failed > 0 {
			out["overallResult"] = "FAIL"
		}
	}
	return out
}
