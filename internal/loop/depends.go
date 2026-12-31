package loop

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxDepends is how many issues one issue may wait for: each is a read of
// GitHub, and the body is anyone's text.
const MaxDepends = 20

// Depends is what an issue body says must be closed before it is built
// (#176).
type Depends struct {
	Issues []int
	// Unread is why chuck cannot tell what the body names, in fixed words;
	// "" when it can. The issue is held for a person then: a dependency
	// nobody read must never pass for one that is closed.
	Unread string
}

var (
	headingRe = regexp.MustCompile(`^[ \t]{0,3}(#{1,6})[ \t]`)
	listRe    = regexp.MustCompile(`^[ \t>]*(?:[-*+]|[0-9]+[.)])[ \t]`)
	// marker is what may stand before a line's words: quote, list, checkbox.
	marker    = `[ \t>]*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)*(?:\[[ xX]\][ \t]+)?`
	markerRe  = regexp.MustCompile(`^` + marker)
	dependsRe = regexp.MustCompile(`(?i)^[ \t]*(#{1,6}[ \t]+)?` + marker + `[*_]*Depends on([*_]*(?:[^\w*_].*)?)$`)
	// refRe is an issue: owner/repo#N or a link to its page, #N, or the
	// same said as GH-N, "issue N" or "PR N".
	refRe = regexp.MustCompile(`(?i)(?:https?://(?:www\.)?github\.com/)?([\w.-]+/[\w.-]+)(?:/(?:issues|pull)/|#)([0-9]+)\b|` +
		`\b(?:GH-|(?:issues?|prs?|pull requests?)[ \t]*#?)([0-9]+)\b|(\w*)#([0-9]+)\b`)
	// bareRe and rangeRe look at a line whose issues are each made one "#":
	// a number standing where an issue would, and a range.
	bareRe  = regexp.MustCompile(`(?i)(?:^|[,;&+]|#[ \t]*/|\b(?:and|or|plus|then|also)\b)[ \t*_(\[]*[0-9]+\b|#[*_)\]]*[ \t]+[0-9]+\b`)
	rangeRe = regexp.MustCompile(`(?i)[#0-9][*_)\]]*[ \t]*(?:[-–—…]|(?:up )?to|thru|through|till|until)[ \t]*[*_(\[]*#|#[*_)\]]*[ \t]*(?:[-–—…]|(?:up )?to|thru|through|till|until)[ \t]*[*_(\[]*[0-9]`)
	dotsRe  = regexp.MustCompile(`\.\.+`)
	// What a line says it blocks is not what it waits for.
	blocksNoneRe = regexp.MustCompile(`(?i)^\W*(?:un)?blocks\b`)
	blocksRe     = regexp.MustCompile(`(?i)\b(?:un)?blocks\b`)
	// A sentence after the first counts only if it opens with an issue.
	sentenceRe = regexp.MustCompile(`[.!?][)\]*_"']*(?:[ \t]+|$)`)
	alsoRe     = regexp.MustCompile(`(?i)^[ \t*_(\[]*(?:(?:and|also|plus)[ \t]+)?`)
	// "None" holds nothing, unless what follows takes it back.
	noneRe   = regexp.MustCompile(`(?i)^\W*(?:none|nothing|n/?a|nil|no(?: (?:other|open))?(?: (?:issues?|dependenc(?:y|ies)))?)(?: (?:yet|at all|else|here|so far))?[*_]*[ \t]*(?:$|[.!;(\n–—-])`)
	exceptRe = regexp.MustCompile(`(?i)\b(?:but|except|besides|apart|aside|than|only|until|unless|after|once|needs?|requires?|waits?)\b|[0-9]`)
	// lowerRe is a line that may go on from the one before, and andRe one
	// that does; endedRe is one that ended its sentence, and wholeRe one
	// that may have.
	andRe   = regexp.MustCompile(`(?i)^[\s>*_(\["']*(?:and|or|plus|then|but|except|until|unless)\b`)
	lowerRe = regexp.MustCompile(`^[\s>*_(\["']*[\p{Ll}]`)
	endedRe = regexp.MustCompile(`[.!?][)\]*_"']*$`)
	wholeRe = regexp.MustCompile(`[.!?;)\]*_"'0-9]$`)
	wordRe  = regexp.MustCompile(`\w`)
)

// DependsOn reads what issue self of repo ("owner/name") waits for. The
// words are "Depends on" at the start of a line or heading; the issues are
// on that line and in what goes with it (under). On each line the first
// sentence counts, up to "blocks". Every line is read at most once: the
// body may be long, and the engine holds its lock meanwhile.
func DependsOn(repo string, self int, body string) Depends {
	shown, hidden, inline := uncomment(body)
	h := parseDepends(repo, self, hidden)
	// A template's "Depends on: #N" says nothing. Any other nobody saw when
	// they approved, or chuck misread what they saw: a "<!--" further along
	// a line may only be text.
	if len(h.Issues) > 0 || h.Unread != "" && h.Unread != noIssue || slices.ContainsFunc(strings.Split(inline, "\n"), dependsRe.MatchString) {
		return Depends{Unread: "it has a \"Depends on\" inside an HTML comment"}
	}
	return parseDepends(repo, self, shown)
}

// OnlyOwnPlan is why an issue is held that names nothing but its own plan.
const OnlyOwnPlan = "its \"Depends on\" names only the plan it is part of, which cannot end before it"

const noIssue = "its \"Depends on\" names no issue chuck can read as #N"

func parseDepends(repo string, self int, body string) Depends {
	var d Depends
	lines := strings.Split(body, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	for i, said := 0, 0; i < len(lines); i++ {
		m := dependsRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		if said++; said > MaxDepends {
			return Depends{Unread: "it says \"Depends on\" more than " + strconv.Itoa(MaxDepends) + " times"}
		}
		rest := strings.Trim(m[2], " \t*_")
		more, torn := under(lines[i:], strings.Count(m[1], "#"), rest)
		i += len(more)
		// "Depends on" with nothing or a colon after it introduces a list;
		// "Depends on the reader's role" is only prose.
		label := rest == "" || rest[0] == ':' || strings.HasSuffix(rest, ":")
		found := d.read(repo, self, strings.TrimLeft(rest, ": \t*_"))
		for _, l := range more {
			found = d.read(repo, self, l) || found
		}
		if torn {
			d.Unread = "its \"Depends on\" may run on to a line that names another issue"
		}
		text := rest + "\n" + strings.Join(more, "\n")
		if label && !found && wordRe.MatchString(text) && (!noneRe.MatchString(text) || exceptRe.MatchString(text)) {
			d.Unread = noIssue
		}
	}
	if len(d.Issues) > MaxDepends {
		d.Unread = "it depends on more than " + strconv.Itoa(MaxDepends) + " issues"
	}
	if d.Unread != "" {
		d.Issues = nil
	}
	return d
}

// uncomment parts a body from what stands between "<!--" and "-->", which
// GitHub hides from whoever approves the issue: hidden where the comment
// starts its line, inline where it does not. Inside backticks it is text,
// and one never closed stays.
func uncomment(s string) (shown, hidden, inline string) {
	var b, h, in strings.Builder
	for {
		i := strings.IndexAny(s, "`<")
		if i < 0 {
			break
		}
		b.WriteString(s[:i])
		s = s[i:]
		n := 1
		if s[0] == '`' {
			if end := strings.IndexAny(s[1:], "`\n"); end >= 0 && s[1+end] == '`' {
				n = end + 2
			}
		} else if strings.HasPrefix(s, "<!--") {
			end := strings.Index(s, "-->")
			if end < 0 {
				break
			}
			to, before := &h, b.String()
			if strings.TrimSpace(before[strings.LastIndexByte(before, '\n')+1:]) != "" {
				to = &in
			}
			to.WriteString(s[min(4, end):end] + "\n")
			s = s[end+3:]
			continue
		}
		b.WriteString(s[:n])
		s = s[n:]
	}
	b.WriteString(s)
	return b.String(), h.String(), in.String()
}

// under returns the lines that go with lines[0], a "Depends on" line that
// says rest, itself a heading of that level or, at 0, none:
//   - a heading that names no issue takes its section;
//   - a line that only introduces a list or paragraph takes that;
//   - any other takes the lines its sentence is wrapped on to, and those
//     right below that are list items or open with an issue.
//
// torn says that the last may go on, on a line that names an issue, and
// chuck cannot tell.
func under(lines []string, level int, rest string) (more []string, torn bool) {
	first, lines := lines[0], lines[1:]
	names := refRe.MatchString(rest)
	if level > 0 && !names {
		for i, l := range lines {
			if h := headingRe.FindStringSubmatch(l); h != nil && len(h[1]) <= level {
				return lines[:i], false
			}
		}
		return lines, false
	}
	intro := strings.Trim(rest, ":") == "" || strings.HasSuffix(rest, ":")
	took, list, last := 0, false, rest // took: up to the last line that goes with it
	for i, l := range lines {
		if headingRe.MatchString(l) || dependsRe.MatchString(l) || criterionRe.MatchString(l) {
			break
		}
		if l == "" {
			if intro || level > 0 && took == 0 {
				continue
			}
			break
		}
		item := listRe.MatchString(l)
		if intro {
			// A blank line ends it, unless a list goes on after it, and so
			// does a line at the margin after a list.
			if !item && took > 0 && (took < i || list && l[0] != ' ' && l[0] != '\t') {
				break
			}
			list = list || item
		} else if item {
			if !opens(l) && listRe.MatchString(first) && indent(l) <= indent(first) {
				break // one beside a "- Depends on" is another matter
			}
		} else if !runsOn(last) && !opens(l) {
			lower, whole := level == 0 && lowerRe.MatchString(l), wholeRe.MatchString(last)
			if endedRe.MatchString(last) || noneRe.MatchString(last) && !andRe.MatchString(l) || whole && !lower {
				break
			}
			// A new line though the last one stops short, or the same
			// sentence though that one may have ended.
			torn = torn || lower == whole && !blocksNoneRe.MatchString(l) && !andRe.MatchString(l) && refRe.MatchString(l)
		}
		took, last = i+1, l
	}
	return lines[:took], torn
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

// runsOn says whether a line's list goes on on the next one.
func runsOn(l string) bool {
	return strings.HasSuffix(l, ",") || strings.HasSuffix(l, " and") || strings.HasSuffix(l, "&")
}

// opens says whether a line's first words are an issue.
func opens(l string) bool {
	l = alsoRe.ReplaceAllString(markerRe.ReplaceAllString(l, ""), "")
	at := refRe.FindStringIndex(l)
	return at != nil && at[0] == 0
}

// read adds the issues one line names, and says whether it named any,
// readable or not.
func (d *Depends) read(repo string, self int, line string) bool {
	line = dotsRe.ReplaceAllString(markerRe.ReplaceAllString(line, ""), "…")
	found := false
	for i := 0; line != ""; i++ {
		s := line
		if at := sentenceRe.FindStringIndex(line); at != nil {
			s, line = line[:at[0]], line[at[1]:]
		} else {
			line = ""
		}
		if i > 0 && !opens(s) {
			continue
		}
		if at := refRe.FindStringIndex(s); blocksNoneRe.MatchString(s) {
			continue
		} else if at != nil {
			if b := blocksRe.FindStringIndex(s[at[1]:]); b != nil {
				s = s[:at[1]+b[0]]
			}
		}
		plain := refRe.ReplaceAllString(s, "#")
		if rangeRe.MatchString(plain) {
			d.Unread = "its \"Depends on\" gives a range of issues; chuck reads each by its own #N"
			found = true
			continue
		}
		if bareRe.MatchString(plain) {
			d.Unread = "its \"Depends on\" has a number that may be an issue; chuck reads #N"
			found = true
			continue
		}
		for _, m := range refRe.FindAllStringSubmatch(s, -1) {
			found = true
			n, err := strconv.Atoi(m[2] + m[3] + m[5])
			switch {
			case err != nil || n <= 0 || m[4] != "" || m[1] != "" && !strings.EqualFold(m[1], repo):
				d.Unread = "its \"Depends on\" names something that is not an issue of this repo"
			case n != self && !slices.Contains(d.Issues, n):
				d.Issues = append(d.Issues, n)
			}
		}
	}
	return found
}
