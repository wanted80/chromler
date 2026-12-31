package diagnostic

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

var (
	summaryNoise    = regexp.MustCompile(`(?i)^(?:[\da-f]{8}|[\d.]+\s*ms)$`)
	placeholderHash = regexp.MustCompile(`(?i)[^a-f0-9]`)
	failedText      = regexp.MustCompile(`(?i)^(?:✖|x\b|fail(?:ed)?\b)`)
	networkType     = regexp.MustCompile(`(?i)^(?:slow-2g|[234]g|wifi|ethernet|cellular|bluetooth|wimax|none)$`)
	epochMillis     = regexp.MustCompile(`^[0-9]{12,13}$`)
)

func meaningful(s string) bool {
	hash := placeholderHash.ReplaceAllString(s, "")
	if s == "" || placeholder.MatchString(s) || hash != "" && strings.Trim(hash, "0") == "" {
		return false
	}
	for part := range strings.SplitSeq(s, "|") {
		if _, value, ok := strings.Cut(part, ":"); ok {
			if clean(value) != "" {
				return true
			}
		} else if clean(part) != "" {
			return true
		}
	}
	return false
}

// Preserve the visible inline summaries in cards and time measurements.
// Neither the full dialog nor form values belong in the report.
func retainSummaries(root *goquery.Selection) {
	root.Find(`input,canvas,svg,img,picture,source,template,[hidden],[aria-hidden="true"],.modal-close-btn`).Remove()
	root.Find(".modal-container").Each(func(_ int, wrapper *goquery.Selection) {
		wrapper.SetText(wrapper.Find(".modal-open-btn").First().Text())
	})
	root.Find(`[class*="modal-creep"],[id^="toggle-"],button:not(.modal-open-btn),label:not(.modal-open-btn)[for]`).Remove()
}

func dashboard(doc *goquery.Document) []row {
	root := doc.Find("#fingerprint-data")
	var rows []row
	add := func(label, value string) {
		status := "info"
		if !meaningful(value) {
			status = "failed"
		}
		if value == "" {
			value = "not detected"
		}
		rows = append(rows, row{label, status, value})
	}
	fp := clean(root.Find(".fingerprint-header .ellipsis-all").First().Text())
	add("FP ID", strings.ReplaceAll(strings.TrimPrefix(fp, "FP ID:"), " ", ""))
	fuzzy := clean(doc.Find("#fuzzy-fingerprint .fuzzy-fp").First().Text())
	add("Fuzzy fingerprint", clean(strings.TrimPrefix(fuzzy, "Fuzzy:")))
	for i, label := range []string{"Headless", "Resistance", "WebGL", "Status", "Timezone", "Intl"} {
		strong := root.Find("strong").FilterFunction(func(_ int, n *goquery.Selection) bool { return clean(n.Text()) == label }).First()
		container := strong.Closest(".relative,.col-six,.col-four,.col-twelve")
		if container.Length() == 0 {
			container = strong.Parent()
		}
		var parts []string
		container.Children().Not("strong,span.hash,span.aside-note").Each(func(_ int, x *goquery.Selection) {
			value := clean(x.Text())
			if label == "Status" && len(parts) > 0 && strings.EqualFold(parts[len(parts)-1], "network:") && networkType.MatchString(value) {
				parts[len(parts)-1] += " " + value
				return
			}
			if value != "" && value != label && !summaryNoise.MatchString(value) && len(parts) < 4 {
				parts = append(parts, value)
			}
		})
		if len(parts) > 0 || i < 4 {
			add(label, strings.Join(parts, " | "))
		}
	}
	return rows
}

func entry(n *goquery.Selection, status string) row {
	label, value, _ := strings.Cut(strings.TrimLeft(clean(n.Text()), "✔✖⚠. "), ":")
	return row{clean(label), status, clean(value)}
}

// Some time rows end their marker's parent at the colon. Only accept an
// immediately adjacent, unmarked clock value of the expected type.
func timeEntry(n *goquery.Selection, status string) row {
	r := entry(n, status)
	if r.Value != "" || r.Label != "now epoch time" && r.Label != "utc ISO time" {
		return r
	}
	next := n.Next()
	const marker = ".pass,.fail,.warn,.erratic"
	if next.Is(marker) || next.Find(marker).Length() != 0 {
		return r
	}
	value := clean(next.Text())
	if value == "" && next.Is("time") {
		value = next.AttrOr("datetime", "")
	}
	if r.Label == "now epoch time" {
		if epochMillis.MatchString(value) {
			r.Value = value
		}
	} else if _, err := time.Parse(time.RFC3339Nano, value); err == nil && strings.HasSuffix(value, "Z") {
		r.Value = value
	}
	return r
}

func highlighted(n *goquery.Selection) bool {
	const failures = `.fail,.failed,.fake,.bold-fail,.erratic,[style*="#ca656e"]`
	return n.Is(failures) || n.Find(failures).Length() > 0 || failedText.MatchString(clean(n.Text()))
}

func workerChecks(root *goquery.Selection) []row {
	var rows []row
	root.ChildrenFiltered(".flex-grid.relative").ChildrenFiltered("div").Each(func(_ int, n *goquery.Selection) {
		label := clean(n.ChildrenFiltered("strong").First().Text())
		if label == "" {
			return
		}
		current := row{label, "info", "not detected"}
		if label == "Window" {
			var parts []string
			n.ChildrenFiltered("div").Each(func(_ int, x *goquery.Selection) {
				field := entry(x, "info")
				switch field.Label {
				case "platform", "gpu", "tz", "langs":
					if len(parts) < 4 {
						parts = append(parts, field.Label+": "+field.Value)
					}
				}
			})
			if len(parts) > 0 {
				current.Value = strings.Join(parts, " | ")
			}
		} else if items := n.Find(".worker > div"); items.Length() > 0 {
			var mismatched []string
			items.Each(func(_ int, x *goquery.Selection) {
				key := entry(x, "info").Label
				if highlighted(x) && key != "" && !slices.Contains(mismatched, key) {
					mismatched = append(mismatched, key)
				}
			})
			current.Status = "passed"
			current.Value = "No highlighted mismatches"
			if highlighted(n) || len(mismatched) > 0 {
				current.Status = "failed"
			}
			if len(mismatched) > 0 {
				current.Value = fmt.Sprintf("%d highlighted mismatch(es): %s", len(mismatched), strings.Join(mismatched, ", "))
			}
		}
		rows = append(rows, current)
	})
	return rows
}

func creepRows(doc *goquery.Document, key string) []row {
	root := doc.Find("#fingerprint-data")
	if key == "dashboard" || key == "timezone" {
		retainSummaries(root)
	} else {
		root.Find(`input,button,canvas,svg,img,picture,source,template,.modal-container,.modal-open-btn,.modal-close-btn,[id^="toggle-"],[class*="modal-creep"],label`).Remove()
	}
	var rows []row
	switch key {
	case "dashboard":
		return dashboard(doc)
	case "workers":
		return workerChecks(root)
	case "iframes":
		marker := root.Find(".test-output .fail").First()
		if marker.Length() == 0 {
			marker = root.Find(".test-output .pass").First()
		}
		if marker.Length() == 0 {
			return nil
		}
		status := "passed"
		if marker.HasClass("fail") {
			status = "failed"
		}
		value := strings.TrimLeft(clean(marker.Text()), "✔✖ ")
		if value == "" {
			value = status
		}
		rows = append(rows, row{"Iframe consistency", status, value},
			row{"Contexts inspected", "info", fmt.Sprintf("%d row(s), %d undefined cell(s)", root.Find("tbody tr").Length(), root.Find("td.undefined").Length())})
	case "fonts":
		root.Find(".col-six.relative").Each(func(_ int, n *goquery.Selection) {
			label := clean(n.ChildrenFiltered("strong").First().Text())
			metric := n.ChildrenFiltered(".relative").First()
			if label != "" && metric.Length() > 0 {
				rows = append(rows, row{label, "info", clean(metric.Text())})
			}
		})
	case "timezone":
		seen := map[*html.Node]bool{}
		root.Find(".pass,.fail,.warn,.erratic").Each(func(_ int, n *goquery.Selection) {
			parent := n.Parent()
			if parent.Length() == 0 || seen[parent.Get(0)] {
				return
			}
			seen[parent.Get(0)] = true
			status := "info"
			if n.HasClass("pass") {
				status = "passed"
			} else if n.Is(".fail,.erratic") {
				status = "failed"
			}
			rows = append(rows, timeEntry(parent, status))
		})
	case "window":
		reported := root.Find("div").FilterFunction(func(_ int, n *goquery.Selection) bool {
			return strings.HasPrefix(clean(n.Text()), "reported user agent:")
		}).Last()
		if reported.Length() > 0 {
			rows = append(rows, entry(reported, "info"))
		}
		if guess := root.Find(".block-text").First(); guess.Length() > 0 {
			rows = append(rows, row{"Our guess", "info", clean(guess.Text())})
		}
	case "screen":
		root.Find(".col-six.relative > div").Each(func(_ int, n *goquery.Selection) {
			if !strings.Contains(n.Text(), ":") {
				return
			}
			status := "info"
			if highlighted(n) {
				status = "failed"
			}
			rows = append(rows, entry(n, status))
		})
	}
	return rows
}
