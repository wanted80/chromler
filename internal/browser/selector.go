package browser

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// Keep validation on the inert HTML snapshot. Translate the additional
// Cheerio predicates to Cascadia selectors, leaving quoted values and escapes
// intact.
const quotedCSS = `"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'`

var selectorToken = regexp.MustCompile(`(?is)\\.|/\*.*?\*/|` + quotedCSS +
	`|:contains\(\s*(?:` + quotedCSS + `|(?:[^"'()\\]|\\.)*)\s*\)` +
	`|:(?:is|where|has)\(|:first[\w-]*|[()]`)

func matchesSelector(doc *goquery.Document, selector string) (bool, error) {
	type group struct {
		open  string
		start int
	}
	var groups []group
	var out []byte
	last := 0
	for _, span := range selectorToken.FindAllStringIndex(selector, -1) {
		out = append(out, selector[last:span[0]]...)
		last = span[1]
		token := selector[span[0]:last]
		lower := strings.ToLower(token)
		switch {
		case strings.HasPrefix(token, "/*"):
			// A CSS comment can separate whitespace around a combinator.
			continue
		case lower == "(" || lower == ":is(" || lower == ":where(" || lower == ":has(":
			groups = append(groups, group{lower, len(out)})
			if lower == ":is(" || lower == ":where(" {
				// Specificity has no effect on a Boolean match.
				token = ":not(:not("
			}
		case token == ")" && len(groups) != 0:
			g := groups[len(groups)-1]
			groups = groups[:len(groups)-1]
			switch g.open {
			case ":is(", ":where(":
				token = "))"
			case ":has(":
				anchors, err := relativeAnchors(doc, string(out[g.start+len(g.open):]))
				if err != nil {
					return false, err
				}
				// A space cannot occur in a parsed HTML attribute name. Mark only
				// the inert snapshot and undo every mark, including on errors.
				id := strconv.Itoa(span[0])
				key := "has " + id
				anchors.SetAttr(key, "")
				defer anchors.RemoveAttr(key)
				out = out[:g.start]
				token = `[has\ ` + id + "]"
			}
		case lower == ":first" && len(groups) == 0:
			// Filtering to the first result preserves existence only when
			// it is the last operation on this branch of the selector list.
			if rest := strings.TrimSpace(selector[last:]); rest == "" || rest[0] == ',' {
				token = ":nth-child(n)"
			}
		case strings.HasPrefix(lower, ":contains("):
			token = literalContains(strings.TrimSpace(token[len(":contains(") : len(token)-1]))
		}
		out = append(out, token...)
	}
	match, err := cascadia.Compile(string(append(out, selector[last:]...)))
	return err == nil && doc.FindMatcher(goquery.SingleMatcher(match)).Length() != 0, err
}

type relativeStep struct {
	relation string
	match    cascadia.Selector
}

// Only top-level combinators separate compounds. Quoted values and escapes
// consume their own punctuation, and arguments may contain selector lists.
var relativeToken = regexp.MustCompile(`(?is)\\(?:[a-f0-9]{1,6}\s?|.)|` + quotedCSS +
	`|[()\[\]]|\s*[,>+~]\s*|\s+`)

func relativeAnchors(doc *goquery.Document, selector string) (*goquery.Selection, error) {
	var steps []relativeStep
	anchors := &goquery.Selection{}
	selector = strings.TrimSpace(selector) + ","
	start, depth := 0, 0
	relation := ""
	for _, span := range relativeToken.FindAllStringIndex(selector, -1) {
		tok := strings.TrimSpace(selector[span[0]:span[1]])
		switch tok {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		case "", ">", "+", "~", ",":
			if depth != 0 {
				continue
			}
			if span[0] == start && relation == "" && len(steps) == 0 && tok != "," {
				// A leading >, + or ~ specifies the relation to the subject.
				start, relation = span[1], tok
				continue
			}
			m, err := cascadia.Compile(selector[start:span[0]])
			if err != nil {
				return nil, err
			}
			steps = append(steps, relativeStep{relation, m})
			start, relation = span[1], tok
			if tok == "," {
				anchors = anchors.AddSelection(relativeSubjects(doc, steps))
				steps, relation = steps[:0], ""
			}
		}
	}
	if depth != 0 {
		return nil, errors.New("unbalanced relative selector")
	}
	return anchors, nil
}

// Walk backwards from the last compound to the subject. In :has(> article b)
// the article must be a child of the subject, and the b can be deeper.
func relativeSubjects(doc *goquery.Document, steps []relativeStep) *goquery.Selection {
	last := len(steps) - 1
	nodes := doc.FindMatcher(steps[last].match)
	for i := last; i >= 0; i-- {
		if i != last {
			nodes = nodes.FilterMatcher(steps[i].match)
		}
		switch steps[i].relation {
		case ">":
			nodes = nodes.Parent()
		case "+":
			nodes = nodes.Prev()
		default:
			nodes = predecessors(nodes, steps[i].relation == "~")
		}
	}
	return nodes
}

// Stop at the first shared path so :has(~ *) on a long list stays linear.
func predecessors(nodes *goquery.Selection, siblings bool) *goquery.Selection {
	result := &goquery.Selection{}
	seen := make(map[*html.Node]bool)
	for _, n := range nodes.Nodes {
		for {
			if siblings {
				n = n.PrevSibling
			} else {
				n = n.Parent
			}
			if n == nil || seen[n] {
				break
			}
			seen[n] = true
			if n.Type == html.ElementNode {
				result.Nodes = append(result.Nodes, n)
			}
		}
	}
	return result
}

var cssEscape = regexp.MustCompile(`(?is)\\(?:[a-f0-9]{1,6}\s?|.)`)

// Cascadia's :contains folds case. Encode each literal rune for its
// case-sensitive :matches predicate so punctuation cannot change the regex.
func literalContains(text string) string {
	if len(text) >= 2 && (text[0] == '"' || text[0] == '\'') {
		text = text[1 : len(text)-1]
	}
	text = cssEscape.ReplaceAllStringFunc(text, func(escape string) string {
		if value, err := strconv.ParseUint(strings.TrimSpace(escape[1:]), 16, 32); err == nil {
			return string(rune(value))
		}
		return escape[1:]
	})
	var out strings.Builder
	out.WriteString(":matches(")
	for _, r := range text {
		fmt.Fprintf(&out, `\x{%x}`, r)
	}
	out.WriteByte(')')
	return out.String()
}
