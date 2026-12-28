package web

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Long text a worker or chuck wrote (an intake summary, a reason) laid
// out to read (#165): its paragraphs and list items kept, backticked text
// shown as code by the "text" template, and the end of a long one a Show
// all away. It is only cut from what was written, never rewritten, and
// every part is rendered as text by html/template.

// proseBlock is a paragraph (Text), a heading (Text with Heading) or a
// list (Items).
type proseBlock struct {
	Text    string
	Heading bool
	Items   []string
	Ordered bool
	Start   int // an ordered list's first number, so a list picked up again keeps its numbers
}

// prose is text cut into blocks: Head shows, Rest folds behind Show all.
type prose struct {
	Head []proseBlock
	Rest []proseBlock
}

const (
	// proseShown is about how much of a text shows before Show all, in
	// characters; whole blocks show until it is passed.
	proseShown = 600
	// proseMax is the most of a text kept at all, in characters.
	proseMax = 6000
)

var (
	listMark = regexp.MustCompile(`^(?:([-*•])|(\d{1,3})[.)])\s+(.*)$`)
	// headingMark is a Markdown heading line, as a PR description has
	// them (#185).
	headingMark = regexp.MustCompile(`^#{1,6}\s+(.*\S)\s*#*$`)
)

// proseOf lays s out: a blank line ends a paragraph, a line opening with
// "- ", "* ", "• " or "1. " is a list item, a line indented under an item
// carries it on, a line opening with one to six "#" and a space is a
// heading, and any other line joins the paragraph it is in. Spaces
// inside a line are folded to one.
func proseOf(s string) prose {
	return layOut(clipKeep(proseMax, s))
}

// proseWhole is proseOf without the cut, for a table's history, which
// keeps a reason whole behind its fold.
func proseWhole(s string) prose {
	return layOut(strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")))
}

func layOut(s string) prose {
	var blocks []proseBlock
	var para []string
	flush := func() {
		if len(para) > 0 {
			blocks = append(blocks, proseBlock{Text: strings.Join(para, " ")})
			para = nil
		}
	}
	inList := false
	for _, raw := range strings.Split(s, "\n") {
		line := strings.Join(strings.Fields(raw), " ")
		if line == "" {
			flush()
			inList = false
			continue
		}
		if m := headingMark.FindStringSubmatch(line); m != nil {
			flush()
			blocks = append(blocks, proseBlock{Text: strings.TrimRight(m[1], " #"), Heading: true})
			inList = false
			continue
		}
		if m := listMark.FindStringSubmatch(line); m != nil && m[3] != "" {
			flush()
			ordered := m[2] != ""
			if !inList || blocks[len(blocks)-1].Ordered != ordered {
				b := proseBlock{Ordered: ordered}
				if ordered {
					b.Start, _ = strconv.Atoi(m[2])
				}
				blocks = append(blocks, b)
			}
			last := &blocks[len(blocks)-1]
			last.Items = append(last.Items, m[3])
			inList = true
			continue
		}
		if inList && (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) {
			last := &blocks[len(blocks)-1]
			last.Items[len(last.Items)-1] += " " + line
			continue
		}
		inList = false
		para = append(para, line)
	}
	flush()
	var p prose
	n := 0
	for _, b := range blocks {
		if n > proseShown && len(p.Head) > 0 {
			p.Rest = append(p.Rest, b)
			continue
		}
		p.Head = append(p.Head, b)
		n += utf8.RuneCountInString(b.Text)
		for _, it := range b.Items {
			n += utf8.RuneCountInString(it)
		}
	}
	return p
}

// All is every block, shown and folded.
func (p prose) All() []proseBlock {
	return append(append([]proseBlock(nil), p.Head...), p.Rest...)
}

// clipKeep is s with its line breaks kept, trimmed, cut at a word with
// "…" when it is longer than n characters.
func clipKeep(n int, s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"))
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := n - 1
	for i := cut; i > n/2; i-- {
		if r[i] == ' ' || r[i] == '\n' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(r[:cut]), " \n") + "…"
}

// verdictPart is one part of a run's verdict laid out to read on the run
// page (#165): a label chuck chose and what the worker wrote under it.
type verdictPart struct {
	Label string
	Body  prose
}

// verdictParts lays out a verdict's text fields: its summary, intake's
// questions, and each criterion's and regression's result and notes. The
// raw JSON stays below them. A verdict that does not decode has none.
func verdictParts(js string) []verdictPart {
	var v struct {
		Summary     string   `json:"summary"`
		Questions   []string `json:"questions"`
		Criteria    []check  `json:"criteria"`
		Regressions []check  `json:"regressions"`
	}
	if js == "" || json.Unmarshal([]byte(js), &v) != nil {
		return nil
	}
	var out []verdictPart
	if strings.TrimSpace(v.Summary) != "" {
		out = append(out, verdictPart{Label: "Summary", Body: proseOf(v.Summary)})
	}
	list := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		var b proseBlock
		for _, it := range items {
			b.Items = append(b.Items, clip(proseMax, it))
		}
		out = append(out, verdictPart{Label: label, Body: prose{Head: []proseBlock{b}}})
	}
	list("Questions", v.Questions)
	checks := func(label string, cs []check) {
		var items []string
		for _, c := range cs {
			name := c.ID
			if name == "" {
				name = c.Name
			}
			s := name + " (" + c.Result + ")"
			if c.Notes != "" {
				s += ": " + c.Notes
			}
			items = append(items, s)
		}
		list(label, items)
	}
	checks("Criteria", v.Criteria)
	checks("Regressions", v.Regressions)
	return out
}

type check struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Result string `json:"result"`
	Notes  string `json:"notes"`
}
