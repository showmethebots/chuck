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
	commentRe = regexp.MustCompile(`(?ms)^[ \t]{0,3}<!--.*?-->`)
	headingRe = regexp.MustCompile(`^[ \t]{0,3}#{1,6}[ \t]`)
	// marker is what may stand before a line's words: quote, list, checkbox.
	marker    = `[ \t>]*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)*(?:\[[ xX]\][ \t]+)?`
	markerRe  = regexp.MustCompile(`^` + marker)
	listRe    = regexp.MustCompile(`^[ \t>]*(?:[-*+]|[0-9]+[.)])[ \t]`)
	dependsRe = regexp.MustCompile(`(?i)^[ \t]*(#{1,6}[ \t]+)?` + marker + `[*_]*Depends on([*_]*(?:[^\w*_].*)?)$`)
	// refRe is an issue: #N, owner/repo#N or a link to either's page.
	refRe    = regexp.MustCompile(`(?i)(?:https?://(?:www\.)?github\.com/)?([\w.-]+/[\w.-]+)(?:/(?:issues|pull)/|#)([0-9]+)\b|(\w*)#([0-9]+)\b`)
	rangeRe  = regexp.MustCompile(`(?i)#[0-9]+[ \t]*(?:[-–—]|\.\.+|to|through)[ \t]*#?[0-9]`)
	blocksRe = regexp.MustCompile(`(?i)\b(?:un)?block(?:s|ing)\b`)
	// A sentence after the first counts only if it opens with an issue.
	sentenceRe = regexp.MustCompile(`[.!?][)\]*_"']*(?:[ \t]+|$)`)
	alsoRe     = regexp.MustCompile(`(?i)^[ \t*_(\[]*(?:(?:and|also|plus)[ \t]+)?`)
	noneRe     = regexp.MustCompile(`(?i)^\W*(?:none|nothing|n/?a|nil|no(?:\W*$| (?:other |open )?(?:issues?|dependenc(?:y|ies))))\b`)
	wordRe     = regexp.MustCompile(`\w`)
)

// DependsOn reads what issue self of repo ("owner/name") waits for. The
// words are "Depends on" at the start of a line or heading; the issues are
// on that line, or under it when the line only introduces them. On each
// line the first sentence counts, up to "blocks".
func DependsOn(repo string, self int, body string) Depends {
	var d Depends
	lines := strings.Split(commentRe.ReplaceAllString(body, ""), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	for i, line := range lines {
		m := dependsRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		rest := strings.Trim(m[2], " \t*_")
		// "Depends on" with nothing or a colon after it introduces a list;
		// "Depends on the reader's role" is only prose.
		label := rest == "" || rest[0] == ':' || strings.HasSuffix(rest, ":")
		said := append([]string{rest}, under(lines[i+1:], m[1] != "", rest)...)
		found := false
		for _, s := range said {
			found = d.read(repo, self, s) || found
		}
		text := strings.Join(said, " ")
		if label && !found && wordRe.MatchString(text) && !noneRe.MatchString(text) {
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

// under returns the lines that go with a "Depends on" line which says rest:
// a heading's section when the heading names no issue, the list or
// paragraph after a line that only introduces it, or the lines a trailing
// comma runs on to.
func under(lines []string, heading bool, rest string) []string {
	var out []string
	intro := strings.Trim(rest, ":") == "" || strings.HasSuffix(rest, ":")
	section := heading && !refRe.MatchString(rest)
	list := false
	for _, l := range lines {
		if headingRe.MatchString(l) {
			break
		}
		item, blank := listRe.MatchString(l), l == ""
		switch {
		case section:
		case intro:
			// A blank line ends it, unless a list starts or goes on after it.
			if blank {
				if len(out) > 0 && out[len(out)-1] != "" {
					out = append(out, "")
				}
				continue
			}
			ended := len(out) > 0 && out[len(out)-1] == ""
			if (ended || list && l[0] != ' ' && l[0] != '\t') && !item {
				return out
			}
			list = list || item
		default:
			if prev := append([]string{rest}, out...); blank || !runsOn(prev[len(prev)-1]) {
				return out
			}
		}
		out = append(out, l)
	}
	return out
}

// runsOn says whether a line's list goes on on the next one.
func runsOn(l string) bool {
	return strings.HasSuffix(l, ",") || strings.HasSuffix(l, " and") || strings.HasSuffix(l, "&")
}

// read adds the issues one line names, and says whether it named any,
// readable or not.
func (d *Depends) read(repo string, self int, line string) bool {
	line = markerRe.ReplaceAllString(line, "")
	found := false
	for i := 0; line != ""; i++ {
		s := line
		if at := sentenceRe.FindStringIndex(line); at != nil {
			s, line = line[:at[0]], line[at[1]:]
		} else {
			line = ""
		}
		if i > 0 {
			s = alsoRe.ReplaceAllString(s, "")
			if at := refRe.FindStringIndex(s); at == nil || at[0] != 0 {
				continue
			}
		}
		if at := blocksRe.FindStringIndex(s); at != nil {
			s = s[:at[0]]
		}
		if rangeRe.MatchString(s) {
			d.Unread = "its \"Depends on\" gives a range of issues; chuck reads each by its own #N"
			found = true
			continue
		}
		for _, m := range refRe.FindAllStringSubmatch(s, -1) {
			found = true
			n, err := strconv.Atoi(m[2] + m[4])
			switch {
			case err != nil || n <= 0 || m[3] != "" || m[1] != "" && !strings.EqualFold(m[1], repo):
				d.Unread = "its \"Depends on\" names something that is not an issue of this repo"
			case n != self && !slices.Contains(d.Issues, n):
				d.Issues = append(d.Issues, n)
			}
		}
	}
	return found
}
