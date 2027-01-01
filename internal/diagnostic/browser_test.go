package diagnostic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/browser"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

// The labels and outcomes follow two Belgian CreepJS observations. Only the
// synthetic page values change between incomplete, failed and passing examples.
func addReportFixtures(t *testing.T, docs map[string]string) {
	t.Helper()
	markup := string(sample(t, "creepjs-observed"))
	for _, p := range creepPages {
		_, page, found := strings.Cut(markup, `<template id="`+p.key+`">`)
		page, _, closed := strings.Cut(page, "</template>")
		if !found || !closed {
			t.Fatal("missing example for", p.key)
		}
		page = `<!doctype html><body><div id="fingerprint-data">` + page + `</div>`
		docs["/observed/"+p.key] = page
		populated := strings.NewReplacer("unknown", "sample", "network:</div>", "network: online</div>", "rating:</div>", "rating: sample</div>", "summary:</div>", "summary: sample</div>").Replace(page)
		docs["/failed/"+p.key] = populated
		docs["/passed/"+p.key] = strings.ReplaceAll(populated, `class="fail">✖ failed`, `class="pass">✔ passed`)
		if p.key == "dashboard" {
			// Use the browser's own connection value, delayed beyond network idle.
			docs["/passed/dashboard"] = strings.Replace(populated, "network: online", `<span id="status">network:</span>
				<script>setTimeout(()=>document.getElementById("status").textContent="network: "+(navigator.connection?.effectiveType||""),350)</script>`, 1)
		}
		if p.key == "timezone" {
			docs["/passed/timezone"] = strings.NewReplacer(
				"now epoch time: sample", `now epoch time: <span id="epoch"></span>`,
				"utc ISO time: sample", `utc ISO time: <span id="utc"></span>`,
			).Replace(populated) + `<script>setTimeout(()=>{
				const now=new Date()
				document.getElementById("epoch").textContent=String(now.getTime())
				document.getElementById("utc").textContent=now.toISOString()
			},350)</script>`
		}
	}
	visible := string(sample(t, "sannysoft-visible"))
	var scanner strings.Builder
	for _, key := range checks[11:] {
		fmt.Fprintf(&scanner, `<tr><td>%s</td><td class="passed">ok</td></tr>`, key)
	}
	full := strings.Replace(visible, `<table id="fp2"></table>`, `<table id="fp2">`+scanner.String()+"</table>", 1)
	// A single row is not a finished scan. Render the remaining classless
	// rows later than network idle, without a second network request.
	one, rest, _ := strings.Cut(strings.ReplaceAll(scanner.String(), ` class="passed"`, ""), "</tr>")
	staged := strings.Replace(visible, `<table id="fp2"></table>`, `<table id="fp2">`+one+"</tr></table>", 1)
	delayed, _ := json.Marshal(rest)
	docs["/sannysoft"] = staged + fmt.Sprintf(`<script>setTimeout(()=>document.querySelector("#fp2").insertAdjacentHTML("beforeend",%s),350)</script>`, delayed)
	// Chromium restricts cross-origin localhost requests. Exercise real script
	// execution on one loopback origin and the origin checks at the CDP boundary.
	payload, _ := json.Marshal(scanner.String())
	docs["/failed/sannysoft"] = visible + `<script src="/rows.js"></script><script src="/scanner.js"></script>`
	docs["/rows.js"] = "window.scannerRows=" + string(payload)
	docs["/scanner.js"] = `document.getElementById("fp2").innerHTML=window.scannerRows`
	docs["/passed/sannysoft"] = strings.ReplaceAll(full, "failed", "passed")
}

// Replay partial and complete HTML reports through the production readiness expressions and
// parser. The saved rows are examples, never a score for the Chromium running here.
func TestLocalDiagnosticRendering(t *testing.T) {
	cfg, err := config.Parse(chromler.Example)
	if err != nil {
		t.Fatal(err)
	}
	country, _ := config.BrowserCountry("be")
	cfg.Chromler.Browser.NetworkIdleTimeMs = 50
	cfg.Chromler.Browser.NetworkIdleTimeoutMs = 600
	cfg.Debug.SannysoftTimeoutMs = 5000
	cfg.Debug.CreepjsTimeoutMs = 5000
	// The partial HTML samples omit some page headings used by the readiness checks.
	// Restore those headings without adding any scored rows.
	headings := map[string]string{
		"workers": "Window compared to WorkerGlobalScope • Dedicated • Shared • Service",
		"fonts":   "Lengths",
		"window":  "Our guess:",
		"screen":  "@media search: orientation type:",
	}
	documents := map[string]string{}
	paths := map[string]string{sannyOrigin + "/": "/sannysoft"}
	for _, p := range creepPages {
		page := string(sample(t, p.key))
		_, body, _ := strings.Cut(page, `<div id="fingerprint-data">`)
		body, _, _ = strings.Cut(body, "</body>")
		// Make the markup arrive after the ordinary network-idle interval.
		documents["/"+p.key] = fmt.Sprintf(`<!doctype html><body><template><div id="fingerprint-data"><h2>%s</h2>%s</template>
   <script>setTimeout(()=>document.body.append(document.querySelector('template').content),150)</script>`, headings[p.key], body)
		paths[p.url()] = "/" + p.key
	}
	addReportFixtures(t, documents)
	site := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		doc, ok := documents[r.URL.Path]
		if !ok {
			http.NotFound(out, r)
			return
		}
		out.Header().Set("Cache-Control", "no-store")
		if strings.HasSuffix(r.URL.Path, ".js") {
			out.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(out, doc)
			return
		}
		out.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(out, doc, `<script>document.body.dataset.locale=navigator.language;document.body.dataset.zone=Intl.DateTimeFormat().resolvedOptions().timeZone</script>`)
	}))
	defer site.Close()
	local := func(raw string) bool { return strings.HasPrefix(raw, site.URL+"/") }
	for _, mode := range []string{"headed", "headless"} {
		t.Run(mode, func(t *testing.T) {
			b := cfg.Chromler.Browser
			b.Headless = mode == "headless"
			s, err := browser.New(t.Context(), b, country)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, tc := range []struct {
				name, origin, prefix, verdict string
				pages, total, failed          int
			}{
				{"sannysoft", sannyOrigin, "", "FAIL", 1, 31, 2},
				{"creepjs", creepOrigin, "", "INCOMPLETE", 7, 22, 3},
				{"sannysoft", sannyOrigin, "/failed", "FAIL", 1, 31, 2},
				{"sannysoft", sannyOrigin, "/passed", "PASS", 1, 31, 0},
				{"creepjs", creepOrigin, "/observed", "INCOMPLETE", 7, 54, 2},
				{"creepjs", creepOrigin, "/failed", "FAIL", 7, 54, 1},
				{"creepjs", creepOrigin, "/passed", "PASS", 7, 54, 0},
			} {
				calls := 0
				result, err := Run(t.Context(), cfg, tc.name, []string{tc.origin}, func(ctx context.Context, r model.Request, ready string) (model.Result, map[string]any, map[string]any, error) {
					path, ok := paths[r.URL]
					if !ok || ready == "" || len(r.ExtraBlockStatuses) != 0 {
						t.Fatal("unexpected request", r.URL)
					}
					calls++
					r.URL = site.URL + tc.prefix + path
					r.AllowedOrigins = []string{site.URL}
					h := model.Hooks{Diagnostic: true, ReadyExpression: ready, Resource: local,
						Navigation: func(url string) error {
							if !local(url) {
								return fmt.Errorf("non-local navigation")
							}
							return nil
						},
						OnError:    func(_ string, e *model.Error) error { return e },
						RetryAfter: func(string, string, int64, bool) error { return fmt.Errorf("unexpected cooldown") },
					}
					capture, cancel := context.WithTimeout(ctx, time.Duration(r.TimeoutMs)*time.Millisecond)
					defer cancel()
					page, err := s.Crawl(capture, r, h)
					if err != nil {
						t.Fatalf("%s: %v", path, err)
					}
					html := string(page.Content)
					if !strings.Contains(html, `data-locale="nl-BE"`) || !strings.Contains(html, `data-zone="Europe/Brussels"`) {
						t.Fatalf("%s lost locale or timezone", path)
					}
					return page, s.Runtime(), s.Profile(), nil
				})
				if err != nil || calls != tc.pages || result["overallResult"] != tc.verdict || result["complete"] != (tc.verdict != "INCOMPLETE") || len(result["failedChecks"].([]string)) != tc.failed || result["totalCount"] != tc.total || result["failedCount"] != tc.failed || result["profile"] != s.Profile()["id"] || result["runtimeVersion"] != s.Runtime()["versionString"] {
					data, _ := json.Marshal(result)
					t.Fatalf("%s: %d pages, %v, %s", tc.name, calls, err, data)
				}
				if tc.prefix == "/passed" && tc.name == "creepjs" {
					sections := result["sections"].([]map[string]any)
					card := sections[0]["rows"].([]row)[5]
					times := sections[4]["rows"].([]row)
					instant, parseErr := time.Parse(time.RFC3339Nano, times[9].Value)
					if !networkType.MatchString(strings.TrimPrefix(card.Value, "network: ")) || parseErr != nil || fmt.Sprint(instant.UnixMilli()) != times[8].Value {
						t.Fatal("inconsistent browser measurements")
					}
				}
				if tc.prefix == "/observed" {
					if len(result["missingChecks"].([]string)) != 0 || len(result["incompleteChecks"].([]string)) != 5 || result["passedCount"] != 14 || result["infoCount"] != 38 {
						t.Fatal(result)
					}
				}
				t.Logf("%s%s %s, %d pages, %d saved rows, %d recorded failures, %s %s", tc.name, tc.prefix, tc.verdict, calls, tc.total, tc.failed, result["runtimeVersion"], result["profile"])
			}
		})
	}
}
