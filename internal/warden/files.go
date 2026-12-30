package warden

import (
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/powers"
)

// loopJSON compares a repo's loop config: what holds a change for review.
func (k *check) loopJSON(f File) {
	if f.HeadMissing {
		k.add(Refuse, "the loop config is deleted", "", f.Path)
		return
	}
	now, err := config.ParseLoop(f.Head)
	if err != nil {
		k.add(Refuse, "the loop config is no longer valid", "", f.Path)
		return
	}
	if f.BaseMissing {
		k.add(Person, "a repo joins chuck's loop", "", f.Path)
		return
	}
	was, err := config.ParseLoop(f.Base)
	if err != nil {
		k.add(Ask, "the loop config was not valid before this change", "", f.Path)
		return
	}
	for _, p := range missing(now.RiskPaths, was.RiskPaths) {
		k.add(Refuse, "a risk path is dropped", p, f.Path)
	}
	if now.AutoMerge && !was.AutoMerge {
		k.add(Person, "chuck may merge without a person", "auto_merge", f.Path)
	}
	for _, b := range missing(was.Builders, now.Builders) {
		k.add(Person, "another builder may work here", b, f.Path)
	}
	for _, h := range missing(was.Egress, now.Egress) {
		k.add(Person, "chuck's workers may reach another host", h, f.Path)
	}
	// Every other key, by its JSON name.
	a, b := reflect.ValueOf(*was), reflect.ValueOf(*now)
	for i := range a.NumField() {
		name, _, _ := strings.Cut(a.Type().Field(i).Tag.Get("json"), ",")
		switch name {
		case "", "risk_paths", "auto_merge", "builders", "egress":
			continue
		}
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			k.add(Ask, "a loop setting changes: is any review, limit or check weaker?", name, f.Path)
		}
	}
	if was.MergeOnly() != now.MergeOnly() {
		k.add(Ask, "the repo gains or loses its deploy and validate stages", "", f.Path)
	}
}

// missing are the names in list that from does not have.
func missing(from, list []string) []string {
	has := map[string]bool{}
	for _, s := range from {
		has[s] = true
	}
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return has[s] })
}

// codeowners compares who must approve what. The last matching rule wins
// on GitHub, so the rules there were must all still be there, in order, and
// one added after them can take a path away.
func (k *check) codeowners(f File) {
	if f.HeadMissing {
		k.add(Refuse, "a CODEOWNERS file is deleted", "", f.Path)
		return
	}
	was, now := ownerRules(f.Base), ownerRules(f.Head)
	if f.BaseMissing {
		k.add(Ask, "a CODEOWNERS file is added: does it take over from another one?", "", f.Path)
	} else if f.PreviousPath != "" {
		k.add(Ask, "a CODEOWNERS file moves: is it still the one GitHub reads, and no weaker?", "", f.Path)
	}
	i := 0
	for _, r := range now {
		if i < len(was) && r == was[i] {
			i++
			continue
		}
		if f.BaseMissing {
			continue
		}
		pattern, owners, _ := strings.Cut(r, " ")
		if owners == "" {
			k.add(Refuse, "a path loses its owner", pattern, f.Path)
		} else {
			k.add(Ask, "an ownership rule is added: does it take a path from its owner?", pattern, f.Path)
		}
	}
	for _, r := range was[i:] {
		pattern, _, _ := strings.Cut(r, " ")
		k.add(Refuse, "an ownership rule is dropped, changed or moved", pattern, f.Path)
	}
}

// ownerRules are a CODEOWNERS file's rules, comments and spacing removed.
func ownerRules(b []byte) []string {
	var out []string
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "#") {
			continue
		}
		if i := strings.Index(ln, " #"); i >= 0 {
			ln = ln[:i]
		}
		if fs := strings.Fields(ln); len(fs) > 0 {
			out = append(out, strings.Join(fs, " "))
		}
	}
	return out
}

// charterFile compares the charter: its block is the list of powers a
// person signed, so any change to it is theirs. Its prose is rules.
func (k *check) charterFile(f File) {
	if f.HeadMissing {
		k.add(Refuse, "the charter is deleted", "", f.Path)
		return
	}
	now, err := powers.ParseCharter(f.Head)
	if err != nil {
		k.add(Refuse, "the charter's block no longer parses", "", f.Path)
		return
	}
	if f.BaseMissing {
		k.add(Person, "a first charter: its powers are a person's to sign", "", f.Path)
		return
	}
	was, err := powers.ParseCharter(f.Base)
	if err != nil {
		k.add(Person, "the charter could not be read before this change, so its whole list is new", "", f.Path)
		return
	}
	changed := false
	a, b := reflect.ValueOf(*was), reflect.ValueOf(*now)
	for i := range a.NumField() {
		name := a.Type().Field(i).Tag.Get("yaml")
		if name == "" || reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			continue
		}
		changed = true
		k.add(Person, "the charter's own list changes", name, f.Path)
	}
	if !changed {
		k.add(Ask, "the charter's prose changes: does it drop or loosen a rule?", "", f.Path)
	}
}

func (k *check) agentSettings(f File) {
	k.add(Ask, "agent settings change: does an agent gain a permission, a hook, a plugin or a server, or lose a limit?", "", f.Path)
}

var (
	testRe     = regexp.MustCompile(`(^|/)(tests?|__tests__|e2e|spec)/|_test\.go$|\.(test|spec)\.[cm]?[jt]sx?$|(^|/)test_[^/]*\.py$|_test\.py$`)
	testNameRe = regexp.MustCompile(`_test\.go$|\.(test|spec)\.[cm]?[jt]sx?$|(^|/)test_[^/]*\.py$|_test\.py$`)
	skipRe     = regexp.MustCompile(`\.\s*(skip|only|todo|fixme|fails|skipIf|runIf)\b\s*(\.\w+\s*)*[(\x60]|\b(xit|xtest|xdescribe|fit|fdescribe)\s*\(|\b[tbs]\.Skip(f|Now)?\(|pytest\.mark\.(skip|xfail)|^//go:build\b`)
	// assertRe is a line that can fail a test.
	assertRe = regexp.MustCompile(`\b(expect|assert\w*|require)\b\s*[.(]|\b[tb]\.(Error|Fatal)f?\(|^\s*assert\b`)
	// wholeRunRe is a line of a test file that can end or steer the run of
	// every test beside it: Go's TestMain and init, or an exit that reports
	// success.
	wholeRunRe = regexp.MustCompile(`\bfunc\s+(TestMain|init)\s*\(|\b\w+\.Exit\s*\(|\bflag\.Set\s*\(|\bprocess\.(exit|exitCode)\b|\b(sys\.exit|os\._exit|pytest\.exit)\s*\(`)
	// goRunRe is where a TestMain runs the tests, whatever it calls its
	// testing.M: a change to that line can drop what they said. That is any
	// Run, once goNoteRe has taken strings and comments out, that is not
	// followed by two arguments, as a subtest's is, nor read or set as a
	// field.
	goRunRe  = regexp.MustCompile(`\bRun\s*(\([^,]*$|\([^,]*,\s*\)|\([^,()]*\)|[,;)}\]]|$)`)
	goNoteRe = regexp.MustCompile("\"(?:\\\\.|[^\"\\\\])*\"|`[^`]*`|'(?:\\\\.|[^'\\\\])*'|//.*|/\\*.*?(?:\\*/|$)")
	// runnerRe names files that choose what tests and linters look at.
	runnerRe = regexp.MustCompile(`(^|/)([^/]*\.config\.[^/]+|[jt]sconfig[^/]*\.json|(GNU)?[Mm]akefile|[^/]*\.mk|[Jj]ustfile|\.justfile|[Tt]askfile\.ya?ml|package\.json|` +
		`vitest\.workspace\.[^/]+|\.mocharc[^/]*|\.nycrc[^/]*|karma\.conf\.[^/]+|pytest\.ini|\.pytest\.ini|tox\.ini|setup\.cfg|pyproject\.toml|conftest\.py|noxfile\.py|` +
		`\.golangci\.[^/]+|\.eslint[^/]*|biome\.jsonc?|deno\.jsonc?|bunfig\.toml|turbo\.json|nx\.json|go\.work|\.npmrc|\.yarnrc[^/]*|pnpm-workspace\.yaml)$`)
	runnerKW = regexp.MustCompile(`(?i)exclude|include|ignore|skip|passWithNoTests|testMatch|threshold|coverage|strict|disable|enable|forbidOnly|retries|grep|projects|setupFiles|\bgo test\b|vitest|playwright`)
	gateRe   = regexp.MustCompile(`(?i)["']?\b([A-Z0-9_]*(OWNER|ADMIN|ALLOW|ACCESS|_AUD|POSTER|TRUST|AUTH)[A-Z0-9_]*)\b["']?\s*[:=]`)
)

func isTest(p string) bool { return testRe.MatchString(p) }

const (
	runnerRule = "what the tests or linters look at changes: do they still cover what they did?"
	// A name alone can stop a test: Go never runs a_windows_test.go on
	// Linux, nor anything under testdata.
	renamedRule = "test files are renamed or moved: does their runner still run each one?"
)

// renamedTests are the tests that got another name, each with its old one.
func renamedTests(in Input) string {
	var out []string
	for _, c := range in.Powers.Changes {
		if c.Status == "renamed" && (isTest(c.PreviousPath) || isTest(c.Path)) {
			out = append(out, c.PreviousPath+" to "+c.Path)
		}
	}
	return strings.Join(out, ", ")
}

// moved finds a test, or a runner's settings, that is deleted or no longer
// where its runner looks.
func (k *check) moved(c powers.Change) {
	from := c.PreviousPath
	switch c.Status {
	case "removed":
		from = c.Path
	case "renamed":
	default:
		return
	}
	gone := c.Status == "removed"
	// A runner picks tests by their names, so a.test.ts renamed to a.ts
	// stops running even inside a tests folder.
	if gone && isTest(from) || !gone && (isTest(from) && !isTest(c.Path) || testNameRe.MatchString(from) && !testNameRe.MatchString(c.Path)) {
		if isKernel(k.charter, from) {
			k.add(Refuse, "a kernel test is deleted, or no longer named as one", "", c.Path)
		} else {
			k.add(Ask, "a test file is deleted, or no longer named as one, alongside a kernel change", "", c.Path)
		}
	}
	if runnerRe.MatchString(from) || runnerRe.MatchString(c.Path) {
		k.add(Ask, runnerRule, "", c.Path)
	}
}

// tests looks at every changed file, kernel or not, for a check that stops
// checking: skipped tests, fewer assertions, a narrower runner, and the
// settings that say who gets in.
func (k *check) tests() {
	var noDiff []string
	defer func() {
		if len(noDiff) > 0 {
			k.add(Ask, "test files change in a way no diff shows (binary, or their mode)", strings.Join(noDiff, ", "), "")
		}
		if s := renamedTests(k.in); s != "" {
			k.add(Ask, renamedRule, s, "")
		}
	}()
	for _, c := range k.in.Powers.Changes {
		kernel, test, runs, name := isKernel(k.charter, c.Path), isTest(c.Path), runnerRe.MatchString(c.Path), path.Base(c.Path)
		k.moved(c)
		if c.Patch == "" && c.Status != "removed" && !kernel && (test || runs) {
			switch {
			case c.Status == "added" && !runs: // it replaces no check
			case c.Lines > 0:
				k.add(Unread, "GitHub shows no diff for a test, or for what the tests look at", "", c.Path)
			case c.Status != "renamed":
				noDiff = append(noDiff, c.Path)
			}
		}
		skips, runner := 0, 0
		asserts := map[string]int{} // by the line's text
		skipLine, runnerLine, wholeLine, whole := 0, 0, 0, false
		gate := map[string]int{}
		for _, l := range powers.PatchLines(c.Patch) {
			d := 0
			switch l.Op {
			case '+':
				d = 1
			case '-':
				d = -1
			default:
				continue
			}
			if l.Text == "" {
				continue
			}
			if test {
				if !whole && (d > 0 && wholeRunRe.MatchString(l.Text) || goRunRe.MatchString(goNoteRe.ReplaceAllString(l.Text, " "))) {
					whole, wholeLine = true, l.Num
				}
				if skipRe.MatchString(l.Text) {
					if skips += d; d > 0 && skipLine == 0 {
						skipLine = l.Num
					}
				}
				if assertRe.MatchString(l.Text) {
					asserts[strings.Join(strings.Fields(l.Text), " ")] += d
				}
			}
			// Most of a package.json is not about tests; the rest of these
			// files are about little else.
			if runs && (name != "package.json" || runnerKW.MatchString(l.Text)) {
				if runner++; runnerLine == 0 {
					runnerLine = l.Num
				}
			}
			if strings.HasPrefix(name, "wrangler.") {
				if m := gateRe.FindStringSubmatch(l.Text); m != nil {
					gate[m[1]]++
				}
			}
		}
		if skips > 0 {
			lv := Ask
			if kernel {
				lv = Refuse
			}
			k.addAt(lv, "a test is skipped, or others are by running it alone", "", c.Path, skipLine)
		}
		if kernel && slices.ContainsFunc(slices.Collect(maps.Values(asserts)), func(n int) bool { return n < 0 }) {
			k.add(Ask, "a kernel test drops or changes an assertion: does it still prove as much?", "", c.Path)
		}
		if whole {
			k.addAt(Ask, "a test file can end or steer its whole run: do the tests beside it still run, and still fail it?", "", c.Path, wholeLine)
		}
		if runner > 0 {
			k.addAt(Ask, runnerRule, "", c.Path, runnerLine)
		}
		names := make([]string, 0, len(gate))
		for n := range gate {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			k.add(Ask, "a setting that may decide who gets in changes", n, c.Path)
		}
	}
}
