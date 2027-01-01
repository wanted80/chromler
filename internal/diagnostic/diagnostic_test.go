package diagnostic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/PuerkitoBio/goquery"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestInterruptedReportsAreNotScored(t *testing.T) {
	for _, page := range []check{{key: "sannysoft"}, creepPages[0]} {
		input := io.MultiReader(strings.NewReader("<table><tr><td>partial</td></tr></table>"), iotest.ErrReader(io.ErrUnexpectedEOF))
		if got := readSections(input, page); len(got) != 0 {
			t.Fatalf("scored an interrupted %s response", page.key)
		}
	}
}

func testSettings() config.Config {
	return config.Config{Chromler: config.Chromler{CrawlDeadlineMs: 30000}, Debug: config.Debug{CreepjsTimeoutMs: 1000, SannysoftTimeoutMs: 1000}}
}

func sample(t *testing.T, key string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + key + ".html")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIncompleteReports(t *testing.T) {
	for _, tc := range []struct {
		cmd, origin                  string
		total, passed, failed, pages int
	}{
		{"sannysoft", sannyOrigin, 4, 3, 1, 1},
		{"creepjs", creepOrigin, 22, 4, 3, 7},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			i := 0
			output, err := Run(t.Context(), testSettings(), tc.cmd, []string{tc.origin}, func(ctx context.Context, r model.Request, ready string) (model.Result, map[string]any, map[string]any, error) {
				key := tc.cmd
				if key == "creepjs" {
					key = creepPages[i].key
				}
				if r.URL != (check{key: key}).url() || r.TimeoutMs != 1000 || len(r.ExtraBlockStatuses) != 0 || ready == "" {
					t.Fatalf("unexpected request %#v", r)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("missing deadline")
				}
				i++
				return model.Result{Content: sample(t, key), FinalURL: r.URL + "?private=hidden"}, map[string]any{"versionString": "Chrome/1"}, map[string]any{"id": "windows-nl"}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			missing := output["missingChecks"].([]string)
			if tc.cmd == "sannysoft" && (len(missing) != 27 || slices.Contains(missing, "Permissions") || !slices.Contains(missing, "Chrome")) {
				t.Fatalf("unexpected missing rows %v", missing)
			}
			if tc.cmd == "creepjs" && (!slices.Contains(missing, "Workers / Service") || !slices.Contains(missing, "Screen / orientation type")) {
				t.Fatalf("unexpected missing fields %v", missing)
			}
			t.Logf("%s sample: %d passed, %d failed, %d other, %d missing requirements", tc.cmd, tc.passed, tc.failed, tc.total-tc.passed-tc.failed, len(missing))
			b, _ := json.Marshal(output)
			if strings.Contains(string(b), "private=hidden") {
				t.Fatal("diagnostic query leaked")
			}
			if output["overallResult"] != "INCOMPLETE" || output["complete"] != false || i != tc.pages ||
				output["totalCount"] != tc.total || output["failedCount"] != tc.failed || output["passedCount"] != tc.passed {
				t.Fatalf("report: %s", b)
			}
		})
	}
}

func TestAuthorizationAndStop(t *testing.T) {
	var calls int
	submit := func(_ context.Context, r model.Request, _ string) (model.Result, map[string]any, map[string]any, error) {
		calls++
		if calls == 1 {
			return model.Result{Content: sample(t, "pending"), FinalURL: r.URL}, map[string]any{"versionString": "Chrome/1"}, map[string]any{"id": "windows-nl"}, nil
		}
		return model.Result{}, nil, nil, &model.Error{Code: "SITE_CHALLENGE"}
	}
	_, err := Run(t.Context(), testSettings(), "creepjs", []string{sannyOrigin}, submit)
	var e *model.Error
	if !errors.As(err, &e) || e.Status != 400 || calls != 0 {
		t.Fatal("unauthorized diagnostic started")
	}
	report, err := Run(t.Context(), testSettings(), "creepjs", []string{creepOrigin}, submit)
	if err != nil || calls != 2 || report["completedPages"] != 1 || report["overallResult"] != "INCOMPLETE" || report["error"] != "SITE_CHALLENGE" {
		t.Fatalf("unexpected result %#v, %v", report, err)
	}
}

func TestSannysoftRequiresEveryRow(t *testing.T) {
	for _, tc := range []struct{ value, marker, overall string }{
		{"ok", "passed", "PASS"}, {"Failed", "", "FAIL"},
		{"", "passed", "INCOMPLETE"}, {"computing", "passed", "INCOMPLETE"},
		{"unknown", "", "INCOMPLETE"}, {"unknown", "passed", "INCOMPLETE"},
	} {
		var b strings.Builder
		b.WriteString("<table>")
		for i, key := range checks {
			if i == 11 {
				b.WriteString("</table><table>")
			}
			value, status := "ok", "passed"
			if key == "Permissions" {
				value, status = tc.value, tc.marker
			}
			fmt.Fprintf(&b, "<tr><td>%s (New)</td><td class='result %s'>%s</td></tr>", key, status, value)
		}
		b.WriteString("</table>")
		out, err := Run(t.Context(), testSettings(), "sannysoft", []string{sannyOrigin}, func(context.Context, model.Request, string) (model.Result, map[string]any, map[string]any, error) {
			return model.Result{Content: []byte(b.String()), FinalURL: sannyOrigin + "/"}, map[string]any{"versionString": "Chrome/1"}, map[string]any{"id": "windows-nl"}, nil
		})
		if err != nil || out["totalCount"] != 31 || len(out["missingChecks"].([]string)) != 0 || out["overallResult"] != tc.overall {
			t.Fatalf("%v %#v", err, out)
		}
		if tc.value == "unknown" && tc.marker == "passed" {
			rows := out["sections"].([]map[string]any)[0]["rows"].([]row)
			if rows[4].Status != "passed" || out["complete"] != false ||
				!slices.Equal(out["incompleteChecks"].([]string), []string{"Intoli visible checks / Permissions (New)"}) {
				t.Fatal("lost the original marker or the unresolved value")
			}
		}
	}
}

func TestSannysoftPlainVerdicts(t *testing.T) {
	var markup strings.Builder
	markup.WriteString("<table><tr><td>Other data</td><td>failed</td></tr></table><table>")
	for i, label := range checks {
		if i == 11 {
			markup.WriteString("</table><table>")
		}
		fmt.Fprintf(&markup, "<tr><td>%s (New)</td><td>ok</td></tr>", strings.ToLower(label))
	}
	markup.WriteString("</table>")
	sections := readSections(strings.NewReader(markup.String()), check{key: "sannysoft"})
	out := report(sections, "sannysoft")
	if len(sections) != 2 || out["totalCount"] != 31 || out["passedCount"] != 31 || out["overallResult"] != "PASS" {
		t.Fatal("dropped required plain verdicts or included an unrelated table", out)
	}
}

func TestInvalidCommandAndChangedRuntime(t *testing.T) {
	calls := 0
	submit := func(ctx context.Context, r model.Request, _ string) (model.Result, map[string]any, map[string]any, error) {
		calls++
		key := creepPages[calls-1].key
		return model.Result{Content: sample(t, key), FinalURL: "http://example.invalid/hidden"},
			map[string]any{"versionString": fmt.Sprintf("Chrome/%d", calls)}, map[string]any{"id": "native-de"}, nil
	}
	if _, err := Run(t.Context(), testSettings(), "unknown", []string{creepOrigin}, submit); err == nil || calls != 0 {
		t.Fatal("unknown diagnostic reached coordinator")
	}
	out, err := Run(t.Context(), testSettings(), "creepjs", []string{creepOrigin}, submit)
	if err != nil || out["error"] != "DIAGNOSTIC_BROWSER_CHANGED" || out["complete"] != false || out["overallResult"] != "INCOMPLETE" {
		t.Fatalf("changed runtime accepted: %v %#v", err, out)
	}
	for _, record := range out["observations"].([]map[string]any) {
		if record["url"] != "[redacted]" {
			t.Fatalf("untrusted URL in report: %v", record)
		}
	}
}

func TestMissingChecksRemainIncomplete(t *testing.T) {
	sections := make([]section, len(creepPages))
	for i, p := range creepPages {
		sections[i].check = p
		for _, label := range p.required {
			sections[i].rows = append(sections[i].rows, row{label, "passed", "ok"})
		}
	}
	if got := report(sections, "creepjs")["overallResult"]; got != "PASS" {
		t.Fatal(got)
	}
	sections[1].rows[0].Status = "failed"
	if got := report(sections, "creepjs")["overallResult"]; got != "FAIL" {
		t.Fatal(got)
	}
	sections[1].rows = nil
	if got := report(sections, "creepjs")["overallResult"]; got != "INCOMPLETE" {
		t.Fatal(got)
	}
}

func TestPartialAndMixedTables(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`
		<table><tr><td>irrelevant</td></tr></table>
		<table><tr><th>headline</th></tr>
		<tr><td>obsolete</td><td>not scored</td></tr>
		<tr><td>WebDriver</td><td class="result">passed</td></tr>
		<tr><td>Permissions</td><td>failed</td></tr></table>
		<table><tr><td>Languages</td><td class="result">pending</td></tr></table>
		<table><tr><td>WebGL</td><td class="result">OK</td></tr></table>`))
	if err != nil {
		t.Fatal(err)
	}
	sections := sannyTables(doc)
	if len(sections) != 3 || sections[2].name != "Section 3" || len(sections[0].rows) != 2 {
		t.Fatalf("%#v", sections)
	}
	out := report(sections, "sannysoft")
	if out["unknownCount"] != 1 || out["failedCount"] != 1 || out["passedCount"] != 2 || out["complete"] != false {
		t.Fatalf("%#v", out)
	}
}

func TestCreepPageVariants(t *testing.T) {
	for _, tc := range []struct{ key, markup, expected string }{
		{"workers", `<div class="flex-grid relative"><div>empty</div></div>`, ""},
		{"iframes", `<div class="test-output"><span class="pass">passed</span><span class="fail">failed</span></div>`, "failed"},
		{"iframes", `<div class="test-output">computing</div>`, ""},
		{"iframes", `<div class="test-output"><span class="fail">✖</span></div>`, "failed"},
		{"timezone", `<div>system health: <span class="erratic">unstable</span><span class="warn">warning</span></div>`, "failed"},
		{"screen", `<div class="col-six relative"><div>heading</div><div class="fail">size: unavailable</div></div>`, "failed"},
		{"dashboard", "", "failed"},
	} {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<div id="fingerprint-data">` + tc.markup + `</div>`))
		if err != nil {
			t.Fatal(err)
		}
		rows := creepRows(doc, tc.key)
		if tc.expected == "" {
			if len(rows) != 0 {
				t.Errorf("%s unexpected rows: %#v", tc.key, rows)
			}
			continue
		}
		if len(rows) == 0 || rows[0].Status != tc.expected || rows[0].Value == "" {
			t.Errorf("%s: %#v", tc.key, rows)
		}
	}
}

func TestUnfinishedScanner(t *testing.T) {
	out, err := Run(t.Context(), testSettings(), "sannysoft", []string{sannyOrigin}, func(context.Context, model.Request, string) (model.Result, map[string]any, map[string]any, error) {
		return model.Result{Content: sample(t, "sannysoft-visible")}, map[string]any{"versionString": "Chrome/156"}, map[string]any{"id": "windows-be"},
			&model.Error{Code: "DIAGNOSTIC_NOT_READY", Phase: "page-ready", UpstreamStatus: 200}
	})
	if err != nil || out["failedPage"] != "sannysoft" || out["phase"] != "page-ready" || out["complete"] != false || out["overallResult"] != "INCOMPLETE" {
		t.Fatalf("%v %v", err, out)
	}
	part := out["partial"].(map[string]any)
	if part["passedCount"] != 9 || part["failedCount"] != 2 || len(part["missingChecks"].([]string)) != 20 || part["complete"] != false {
		t.Fatal(part)
	}
}

func TestScannerWithoutCellClasses(t *testing.T) {
	html := string(sample(t, "sannysoft-visible"))
	var rows strings.Builder
	for i, key := range checks[11:] {
		status := "ok"
		if i == 0 {
			status = "FAIL"
		}
		fmt.Fprintf(&rows, "<tr><td>%s</td><td>%s</td><td><pre>unused</pre></td></tr>", key, status)
	}
	doc := strings.Replace(html, `<table id="fp2"></table>`, `<table id="fp2">`+rows.String()+"</table>", 1)
	sections := readSections(strings.NewReader(doc), check{key: "sannysoft"})
	out := report(sections, "sannysoft")
	if out["totalCount"] != 31 || out["failedCount"] != 3 || out["overallResult"] != "FAIL" || len(out["missingChecks"].([]string)) != 0 {
		t.Errorf("classless scanner: %v", out)
	}
}

func TestDashboardVisibleValues(t *testing.T) {
	sections := readSections(strings.NewReader(`<div id="fingerprint-data">
		<div class="relative"><strong>Headless</strong><div>rating: <label class="modal-open-btn">low</label></div></div>
		<div class="relative"><strong>WebGL</strong><div>summary: <label>available</label></div></div>
		<div class="relative"><strong>Status</strong><div>network: <span class="modal-container"><label class="modal-open-btn">online</label>
		<div class="modal-creep">hidden details</div><label class="modal-close-btn">close</label></span></div></div>
		</div>`), creepPages[0])
	got := sections[0].rows
	for i, want := range map[int]string{2: "rating: low", 4: "summary: available", 5: "network: online"} {
		if got[i].Value != want || got[i].Status != "info" {
			t.Errorf("expected %q, got %+v", want, got[i])
		}
	}
}

func TestScannerVerdicts(t *testing.T) {
	markup := `<table><tr><td>not a check</td><td>ok</td></tr></table>
	<table id="fp2">
	<tr><td>PHANTOM_UA</td><td><span class="failed">mismatch</span></td></tr>
	<tr><td>PHANTOM_MEMORY</td><td>info</td></tr>
	<tr><td>VIDEO_CODECS</td><td>pending</td></tr>
	<tr><td>HEADCHR_UA</td><td><span class="passed">found</span></td><td><table><tr><td>irrelevant</td></tr></table></td></tr>
	<tr><td>CHR_MEMORY</td><td class="passed">FAILED</td></tr>
	</table>`
	sections := readSections(strings.NewReader(markup), check{key: "sannysoft"})
	out := report(sections, "sannysoft")
	if len(sections) != 1 || out["totalCount"] != 4 || out["failedCount"] != 2 || out["passedCount"] != 1 || out["unknownCount"] != 1 || out["overallResult"] != "INCOMPLETE" {
		t.Fatal(out)
	}
}

func TestTimeSummaries(t *testing.T) {
	sections := readSections(strings.NewReader(`<div id="fingerprint-data">
		<div><span class="pass">✔</span>now epoch time: <label class="modal-open-btn">946684800000</label></div>
		<div><span class="pass">✔</span>utc ISO time: <label>2000-01-01T00:00:00.000Z</label><span hidden>private</span></div>
		<div><span class="pass">✔</span>unset: <input value="private"><label class="modal-close-btn">close</label></div>
	</div>`), check{key: "timezone"})
	if got := sections[0].rows; len(got) != 3 || got[0].Value != "946684800000" || got[1].Value != "2000-01-01T00:00:00.000Z" || got[2].Value != "" {
		t.Fatal(got)
	}
}

// A second visible Status line can change the extraction count while the
// network field remains empty. Neither observation establishes completeness.
func TestCreepJSFollowUp(t *testing.T) {
	docs := map[string]string{}
	addReportFixtures(t, docs)
	for _, tc := range []struct {
		extra  string
		failed int
	}{{"", 2}, {"<div>another measurement</div>", 1}} {
		var sections []section
		for _, page := range creepPages {
			html := strings.NewReplacer(
				"rating:</div>", "rating: <label class=\"modal-open-btn\">value</label></div>",
				"summary:</div>", "summary: <label>value</label></div>",
				"network:</div>", "network:</div>"+tc.extra,
				"now epoch time: sample", "now epoch time:",
				"utc ISO time: sample", "utc ISO time:",
			).Replace(docs["/observed/"+page.key])
			sections = append(sections, readSections(strings.NewReader(html), page)...)
		}
		out := report(sections, "creepjs")
		want := []string{"Main dashboard / Resistance", "Main dashboard / Status", "Timezone / now epoch time", "Timezone / utc ISO time", "Timezone / reduced timer precision"}
		if out["overallResult"] != "INCOMPLETE" || out["totalCount"] != 54 || out["passedCount"] != 14 || out["failedCount"] != tc.failed || !slices.Equal(out["incompleteChecks"].([]string), want) || !slices.Contains(out["failedChecks"].([]string), "Iframes / Iframe consistency") {
			t.Fatal(out)
		}
	}
}

func TestAdjacentMeasurements(t *testing.T) {
	// Measurements can wrap to the next line. Never use an unrelated field,
	// an invalid date, or an adjacent card's contents as evidence.
	for _, tc := range []struct{ label, sibling, want string }{
		{"now epoch time", "<span>946684800000</span>", "946684800000"},
		{"now epoch time", "<span>private</span>", ""},
		{"utc ISO time", "<time datetime=\"2000-01-01T00:00:00Z\"></time>", "2000-01-01T00:00:00Z"},
		{"utc ISO time", "<div>2000-02-31T00:00:00.000Z</div>", ""},
		{"reported location", "<span>946684800000</span>", ""},
		{"now epoch time", "<span class=\"fail\">946684800000</span>", ""},
	} {
		raw := `<div id="fingerprint-data"><div><span class="pass">✔</span>` + tc.label + `:</div>` + tc.sibling + `</div>`
		got := readSections(strings.NewReader(raw), check{key: "timezone"})[0].rows[0]
		if got.Value != tc.want {
			t.Errorf("%s %q: got %q", tc.label, tc.sibling, got.Value)
		}
	}
	for _, tc := range []struct{ value, want string }{
		{"4g", "network: 4g"},
		{"memory: 8GB", "network: | memory: 8GB"},
		{"unrelated text", "network: | unrelated text"},
	} {
		raw := `<div id="fingerprint-data"><div class="relative"><strong>Status</strong><div>network:</div><div>` + tc.value + `</div></div></div>`
		r := readSections(strings.NewReader(raw), creepPages[0])[0].rows[5]
		if r.Value != tc.want {
			t.Errorf("expected %q, got %q", tc.want, r.Value)
		}
	}
}
