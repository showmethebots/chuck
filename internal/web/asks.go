package web

import (
	"regexp"
	"strings"
)

// ask is one of chuck's questions laid out to read (#153): the question
// itself, what it says around it, its lettered options and the option
// intake recommends. It is cut from intake's own words by their shape
// ("Options: (a) ...; (b) ...", "Recommended: ..."), never rewritten, so
// a question in another shape is shown whole as Question.
type ask struct {
	Question    string
	Context     string
	Options     []askOption
	Recommended string
	// Why is what a recommendation that names an option says after it
	// ("(a), so ..."), shown under the marked option (#159).
	Why string
}

// askOption is one lettered option; Picked marks the one Recommended names.
type askOption struct {
	Key    string
	Text   string
	Picked bool
}

var (
	optionMark = regexp.MustCompile(`\(([a-h])\)\s+`)
	pickedMark = regexp.MustCompile(`^\(([a-h])\)`)
)

// parseAsk lays one question out. Every part is a slice of q, so nothing
// is added to what intake wrote but the layout.
func parseAsk(q string) ask {
	q = strings.TrimSpace(q)
	var a ask
	head := q
	if i := strings.LastIndex(head, "Recommended:"); i >= 0 {
		a.Recommended = strings.TrimSpace(head[i+len("Recommended:"):])
		head = strings.TrimSpace(head[:i])
	}
	if i := strings.Index(head, "Options:"); i >= 0 {
		if opts := splitOptions(head[i+len("Options:"):]); len(opts) >= 2 {
			a.Options = opts
			head = strings.TrimSpace(head[:i])
		}
	}
	a.Question, a.Context = head, ""
	if i := questionEnd(head); i >= 0 && i < len(head)-1 {
		a.Question = strings.TrimSpace(head[:i+1])
		a.Context = strings.TrimSpace(head[i+1:])
	}
	if m := pickedMark.FindStringSubmatch(a.Recommended); m != nil {
		picked := false
		for i := range a.Options {
			a.Options[i].Picked = a.Options[i].Key == m[1]
			picked = picked || a.Options[i].Picked
		}
		// "Recommended: (a)." says nothing the marked option does not, and
		// "(a), so ..." keeps only its reason: the option is marked.
		if picked {
			a.Why, a.Recommended = recReason(a.Recommended[len(m[0]):]), ""
		}
	}
	if a.Question == "" {
		return ask{Question: q}
	}
	return a
}

// recReason is what a recommendation says after naming its option, its
// first letter raised: ", so fixing it is enough." reads "So fixing it is
// enough." Nothing is left when it only named the option.
func recReason(rest string) string {
	rest = strings.TrimLeft(rest, " ,;:.")
	if strings.Trim(rest, " .") == "" {
		return ""
	}
	if c := rest[0]; c >= 'a' && c <= 'z' {
		rest = string(c-'a'+'A') + rest[1:]
	}
	return rest
}

// questionEnd is the index of the "?" that ends the question: the first
// outside backticks with a space or the end after it, so a "?" in code or
// a URL query does not cut the question. -1 if there is none.
func questionEnd(s string) int {
	code := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '`':
			code = !code
		case '?':
			if !code && (i == len(s)-1 || s[i+1] == ' ' || s[i+1] == '\n' || s[i+1] == '\t') {
				return i
			}
		}
	}
	return -1
}

// splitOptions cuts "(a) one; (b) two, or (c) three." into its options,
// in order, only when the letters run a, b, c from the start.
func splitOptions(s string) []askOption {
	marks := optionMark.FindAllStringSubmatchIndex(s, -1)
	if len(marks) < 2 || strings.TrimSpace(s[:marks[0][0]]) != "" {
		return nil
	}
	var out []askOption
	for i, m := range marks {
		if key := s[m[2]:m[3]]; key != string(rune('a'+i)) {
			return nil
		}
		end := len(s)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		text := strings.TrimSpace(s[m[1]:end])
		text = strings.TrimSuffix(text, " or")
		text = strings.TrimRight(text, ";,")
		out = append(out, askOption{Key: s[m[2]:m[3]], Text: strings.TrimSpace(text)})
	}
	return out
}

// span is a run of text, Code when intake wrote it between backticks and
// Bold between double asterisks (#185).
type span struct {
	Text string
	Code bool
	Bold bool
}

// spans cuts s at its backticks so a template shows `x` as code, and the
// text between them at its double asterisks so it shows **x** as bold.
// An unclosed mark is left as text.
func spans(s string) []span {
	var out []span
	for {
		i := strings.Index(s, "`")
		if i < 0 {
			break
		}
		j := strings.Index(s[i+1:], "`")
		if j < 0 {
			break
		}
		if i > 0 {
			out = append(out, bolds(s[:i])...)
		}
		if j > 0 {
			out = append(out, span{Text: s[i+1 : i+1+j], Code: true})
		}
		s = s[i+2+j:]
	}
	if s != "" {
		out = append(out, bolds(s)...)
	}
	return out
}

// bolds cuts plain text at its double asterisks.
func bolds(s string) []span {
	var out []span
	for {
		i := strings.Index(s, "**")
		if i < 0 {
			break
		}
		j := strings.Index(s[i+2:], "**")
		if j < 0 {
			break
		}
		if i > 0 {
			out = append(out, span{Text: s[:i]})
		}
		if j > 0 {
			out = append(out, span{Text: s[i+2 : i+2+j], Bold: true})
		}
		s = s[i+4+j:]
	}
	if s != "" {
		out = append(out, span{Text: s})
	}
	return out
}

// askChoice is one choice the answer form offers for a question (#163):
// one of its lettered options, chuck's recommendation when it names none
// of them, or Yes and No for a plain yes/no question. Every field is a
// slice of what intake wrote or fixed text, like the rest of an ask.
type askChoice struct {
	Value string // what the form sends: an option's letter, "rec", "yes" or "no"
	Key   string // the letter shown, if any
	Text  string
	Rec   bool // the recommended choice, picked already on the form
}

// Choices are the choices the answer form offers for a, in order; the
// form adds Something else after them. A question with no options, no
// recommendation and no yes/no shape has none.
func (a ask) Choices() []askChoice {
	var out []askChoice
	picked := false
	for _, o := range a.Options {
		out = append(out, askChoice{Value: o.Key, Key: o.Key, Text: o.Text, Rec: o.Picked})
		picked = picked || o.Picked
	}
	switch {
	case a.Recommended != "" && !picked:
		out = append(out, askChoice{Value: "rec", Text: a.Recommended, Rec: true})
	case len(out) == 0 && yesNo(a.Question):
		out = append(out, askChoice{Value: "yes", Text: "Yes"}, askChoice{Value: "no", Text: "No"})
	}
	return out
}

// yesNo says whether q reads as a plain yes/no question: it opens with a
// verb that asks one ("Should", "Is", "Can", ...) and offers no "or".
func yesNo(q string) bool {
	first, _, _ := strings.Cut(q, " ")
	switch strings.ToLower(first) {
	case "should", "is", "are", "does", "do", "did", "can", "could", "will", "would", "must", "may", "has", "have", "was", "were", "shall":
	default:
		return false
	}
	low := strings.ToLower(q)
	return !strings.Contains(low, " or ") && !strings.Contains(low, ",or ")
}
