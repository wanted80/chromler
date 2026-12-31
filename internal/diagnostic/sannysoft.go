package diagnostic

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

var checks = []string{
	"User Agent", "WebDriver", "WebDriver Advanced", "Chrome", "Permissions",
	"Plugins Length", "Plugins is of type PluginArray", "Languages", "WebGL Vendor",
	"WebGL Renderer", "Broken Image Dimensions", "PHANTOM_UA", "PHANTOM_PROPERTIES",
	"PHANTOM_ETSL", "PHANTOM_LANGUAGE", "PHANTOM_WEBSOCKET", "MQ_SCREEN",
	"PHANTOM_OVERFLOW", "PHANTOM_WINDOW_HEIGHT", "HEADCHR_UA", "HEADCHR_CHROME_OBJ",
	"HEADCHR_PERMISSIONS", "HEADCHR_PLUGINS", "HEADCHR_IFRAME", "CHR_DEBUG_TOOLS",
	"SELENIUM_DRIVER", "CHR_BATTERY", "CHR_MEMORY", "TRANSPARENT_PIXEL", "SEQUENTUM", "VIDEO_CODECS",
}

// A scanner can populate its table in batches after network idle. Wait for
// the same labels the parser requires, regardless of the cells' CSS classes.
var sannyReady = `(()=>{
 const labels=new Set(), tables=new Set()
 for(const table of document.querySelectorAll("table")){
  for(const row of table.rows){
   const label=row.cells[0]?.textContent.replace(/\s*\((?:old|new)\)/gi,"").trim().replace(/\s+/g," ").toLowerCase()
   const value=row.cells[1]?.textContent.trim()
   if(label&&value&&!/pending|computing|unparsed/i.test(value)){
    labels.add(label)
    tables.add(table)
   }
  }
 }
 return tables.size>=2&&["` + strings.Join(checks, `","`) + `"].every(s=>labels.has(s.toLowerCase()))
})()`

var suffix = regexp.MustCompile(`(?i)\s*\((?:old|new)\)`)
var failed = regexp.MustCompile(`(?i)\bfailed\b|^(?:fail|ko|not passed)$`)
var passed = regexp.MustCompile(`(?i)\bpassed\b`)

func normalizeLabel(label string) string {
	return strings.ToLower(clean(suffix.ReplaceAllString(label, "")))
}

func sannyTables(doc *goquery.Document) []section {
	var sections []section
	var heading string
	doc.Find("h1,h2,h3,h4,h5,h6,table").Each(func(_ int, item *goquery.Selection) {
		if !item.Is("table") {
			heading = clean(item.Text())
			return
		}
		name := heading
		heading = ""
		marked := item.Find(".passed,.failed,.result").Length() != 0
		if name == "" {
			switch len(sections) {
			case 0:
				name = "Intoli visible checks"
			case 1:
				name = "Fingerprint Scanner checks"
			default:
				name = fmt.Sprintf("Section %d", len(sections)+1)
			}
		}
		var rows []row
		item.Find("tr").Each(func(_ int, tr *goquery.Selection) {
			if tr.Closest("table").Get(0) != item.Get(0) {
				return
			}
			cells := tr.ChildrenFiltered("td,th")
			label := clean(cells.First().Text())
			if label == "" || cells.Length() < 2 {
				return
			}
			// Both tables can contain plain text verdicts. Only accept a
			// classless table for known labels, never unrelated page data.
			normalized := normalizeLabel(label)
			required := slices.ContainsFunc(checks, func(name string) bool { return strings.EqualFold(name, normalized) })
			if !marked && !required {
				return
			}
			result := cells.Slice(1, goquery.ToEnd).Filter(".passed,.failed,.result").First()
			if result.Length() == 0 {
				result = cells.Eq(1)
			}
			value := clean(result.Text())
			status := "unknown"
			switch {
			case result.HasClass("failed") || result.Find(".failed").Length() > 0 || failed.MatchString(value):
				status = "failed"
			case result.HasClass("passed") || result.Find(".passed").Length() > 0 || passed.MatchString(value) || strings.EqualFold(value, "ok"):
				status = "passed"
			case !required && !result.HasClass("result"):
				return
			}
			if value == "" {
				value = "pending"
			}
			rows = append(rows, row{label, status, value})
		})
		if len(rows) > 0 {
			sections = append(sections, section{check{name: name}, rows})
		}
	})
	return sections
}
