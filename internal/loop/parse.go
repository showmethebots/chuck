package loop

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	criterionRe  = regexp.MustCompile(`(?m)^[ \t]*[-*][ \t]*\[[ xX]\][ \t]*(AC-[0-9]+)[ \t]*:`)
	supersedesRe = regexp.MustCompile(`(?m)^[ \t]*Supersedes:[ \t]*#([0-9]+)[ \t]+(AC-[0-9]+)[ \t\r]*$`)
)

// IssueCriteria are the AC-n ids of the checklist lines in an issue body
// ("- [ ] AC-1: ..."), in order, each once. The body is anyone's text, but
// an id it adds only makes validation stricter: every id must pass.
func IssueCriteria(body string) []string {
	var ids []string
	for _, m := range criterionRe.FindAllStringSubmatch(body, -1) {
		ids = appendOnce(ids, m[1])
	}
	return ids
}

// SupersedesTargets are the "#N AC-n" tests an issue body's Supersedes
// lines name, each once.
func SupersedesTargets(body string) []string {
	var out []string
	for _, m := range supersedesRe.FindAllStringSubmatch(body, -1) {
		out = appendOnce(out, "#"+m[1]+" "+m[2])
	}
	return out
}

var (
	dependsRe = regexp.MustCompile(`(?im)^[ \t]*(?:[-*][ \t]+)?[*_]{0,2}Depends on\b(.*)$`)
	// issueRef is a bare #N: not owner/repo#N, which is another repo's.
	issueRef = regexp.MustCompile(`(?:^|[^\w/.#-])#([0-9]{1,9})\b`)
)

// DependsOn lists the issues an issue body says must be closed before it is
// built (#176): every #N on a line that starts with "Depends on", in order,
// each once.
func DependsOn(body string) []int {
	var out []int
	for _, line := range dependsRe.FindAllStringSubmatch(body, -1) {
		for _, m := range issueRef.FindAllStringSubmatch(line[1], -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// ClosesIssue reports whether a PR body uses a closing keyword on the
// issue ("Closes #12"), which a builder's handoff requires.
func ClosesIssue(body string, issue int) bool {
	re := regexp.MustCompile(fmt.Sprintf(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)[ \t]*:?[ \t]+#%d\b`, issue))
	return re.MatchString(body)
}

// closingRef matches a closing keyword on an issue number in this repo.
var closingRef = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[ \t]*:?[ \t]+#([0-9]{1,9})\b`)

// ClosedIssues lists the issue numbers a PR body closes, in order, each
// once.
func ClosedIssues(body string) []int {
	var out []int
	for _, m := range closingRef.FindAllStringSubmatch(body, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 || slices.Contains(out, n) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func appendOnce(xs []string, x string) []string {
	for _, y := range xs {
		if strings.EqualFold(y, x) {
			return xs
		}
	}
	return append(xs, x)
}

var criterionTextRe = regexp.MustCompile(`(?m)^[ \t]*[-*][ \t]*\[[ xX]\][ \t]*(AC-[0-9]+)[ \t]*:[ \t]*(.*)$`)

// CriterionTexts maps each AC-n id in an issue body to the text after its
// colon, trimmed. The first line for an id wins.
func CriterionTexts(body string) map[string]string {
	out := map[string]string{}
	for _, m := range criterionTextRe.FindAllStringSubmatch(body, -1) {
		if _, dup := out[m[1]]; !dup {
			out[m[1]] = strings.TrimSpace(m[2])
		}
	}
	return out
}
