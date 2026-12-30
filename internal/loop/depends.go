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
	// bareRe is a number standing where an issue would, once issues are out.
	bareRe  = regexp.MustCompile(`(?i)(?:^|[,;&/+]|\band\b|\bor\b)[ \t]*[0-9]+[ \t]*(?:$|\.$|[,;&/+)]|and\b|or\b)`)
	rangeRe = regexp.MustCompile(`(?i)[0-9][ \t]*(?:[-–—…]|to|through)[ \t]*(?:#|GH-)[0-9]|(?:#|GH-)[0-9]+[ \t]*(?:[-–—…]|to|through)[ \t]*[0-9]`)
	dotsRe  = regexp.MustCompile(`\.\.+`)
	// What a line says it blocks is not what it waits for.
	blocksRe = regexp.MustCompile(`(?i)\b(?:un)?block(?:s|ing)\b`)
	// A sentence after the first counts only if it opens with an issue.
	sentenceRe = regexp.MustCompile(`[.!?][)\]*_"']*(?:[ \t]+|$)`)
	alsoRe     = regexp.MustCompile(`(?i)^[ \t*_(\[]*(?:(?:and|also|plus)[ \t]+)?`)
	// "None" holds nothing, unless what follows takes it back.
	noneRe   = regexp.MustCompile(`(?i)^\W*(?:none|nothing|n/?a|nil|no(?:(?: (?:other|open))? (?:issues?|dependenc(?:y|ies))|[.,;)]|$))(?:$|\W|\b)`)
	exceptRe = regexp.MustCompile(`(?i)\b(?:but|except|only|until|unless|after|once|needs?|requires?|waits?)\b|[0-9]`)
	wordRe   = regexp.MustCompile(`\w`)
)

// DependsOn reads what issue self of repo ("owner/name") waits for. The
// words are "Depends on" at the start of a line or heading; the issues are
// on that line and in what goes with it (under). On each line the first
// sentence counts, up to "blocks". Every line is read at most once: the
// body may be long, and the engine holds its lock meanwhile.
func DependsOn(repo string, self int, body string) Depends {
	var d Depends
	lines := strings.Split(uncomment(body), "\n")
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
		more := under(lines[i:], strings.Count(m[1], "#"), rest)
		i += len(more)
		// "Depends on" with nothing or a colon after it introduces a list;
		// "Depends on the reader's role" is only prose.
		label := rest == "" || rest[0] == ':' || strings.HasSuffix(rest, ":")
		found := d.read(repo, self, strings.TrimLeft(rest, ": \t*_"))
		for _, l := range more {
			found = d.read(repo, self, l) || found
		}
		text := rest + " " + strings.Join(more, " ")
		if label && !found && wordRe.MatchString(text) && (!noneRe.MatchString(text) || exceptRe.MatchString(text)) {
			d.Unread = "its \"Depends on\" names no issue chuck can read as #N"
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

// uncomment takes out the HTML comments GitHub hides from whoever approves
// the issue. One inside backticks is text, and one never closed stays.
func uncomment(s string) string {
	var b strings.Builder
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
			s = s[end+3:]
			continue
		}
		b.WriteString(s[:n])
		s = s[n:]
	}
	b.WriteString(s)
	return b.String()
}

// under returns the lines that go with lines[0], a "Depends on" line that
// says rest, itself a heading of that level or, at 0, none:
//   - a heading that names no issue takes its section;
//   - a line that only introduces a list or paragraph takes that;
//   - any other takes the lines a trailing comma runs on to, and those
//     right below that are list items or open with an issue.
func under(lines []string, level int, rest string) []string {
	first, lines := lines[0], lines[1:]
	names := refRe.MatchString(rest)
	if level > 0 && !names {
		for i, l := range lines {
			if h := headingRe.FindStringSubmatch(l); h != nil && len(h[1]) <= level {
				return lines[:i]
			}
		}
		return lines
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
		} else if !runsOn(last) && !opens(l) && (!item || listRe.MatchString(first) && indent(l) <= indent(first)) {
			break // an item beside a "- Depends on" is another matter
		}
		took, last = i+1, l
	}
	return lines[:took]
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
		if at := blocksRe.FindStringIndex(s); at != nil {
			s = s[:at[0]]
		}
		if rangeRe.MatchString(s) {
			d.Unread = "its \"Depends on\" gives a range of issues; chuck reads each by its own #N"
			found = true
			continue
		}
		if bareRe.MatchString(refRe.ReplaceAllString(s, "#")) {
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
