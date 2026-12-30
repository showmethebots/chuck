// Package warden is chuck's warden lane (#200), run in shadow: it judges a
// pull request that changes the kernel, the files that check every other
// change (rules, CI, gates, the charter), so that one day such a change
// needs no person. Rules in code come first (Check), then a reviewer of
// another model family answers what the rules could not settle (Prompt,
// Judge). It decides nothing: the loop never reads its report, and the
// dashboard only shows it.
//
// The package does no I/O (TestPackageImportsNoIO): the engine reads the
// files and makes the model call. Nothing here takes an issue, a PR's title
// or text, or a comment, so none can reach the prompt.
package warden

import (
	"bytes"
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/powers"
)

// Version is the warden's version. A report made by another version is made
// again.
const Version = 2

// Level is what a finding means for the change.
type Level string

// Levels.
const (
	// Refuse: a check gets weaker. It goes back to the builder.
	Refuse Level = "refuse"
	// Unread: chuck could not read something, so nothing can clear it.
	Unread Level = "unread"
	// Person: the change needs a power nobody granted, or edits the list
	// of powers. That is an architecture decision.
	Person Level = "person"
	// Ask: code cannot tell whether it is a weakening; the reviewer must.
	Ask Level = "ask"
)

// Ask comes before Person so that a report cut at MaxFindings keeps every
// question: there are at most maxQuestions.
var levelOrder = []Level{Refuse, Unread, Ask, Person}

// Finding is one thing a rule saw. Rule and Note are fixed words; What and
// File are names from the PR's files, shown only when plain ASCII.
type Finding struct {
	Level Level  `json:"level"`
	Rule  string `json:"rule"`
	What  string `json:"what,omitempty"`
	File  string `json:"file,omitempty"`
	Line  int    `json:"line,omitempty"`
	// ID names an Ask finding in the prompt; Answer and Why are the
	// reviewer's, once it answered.
	ID     string `json:"id,omitempty"`
	Answer Answer `json:"answer,omitempty"`
	Why    string `json:"why,omitempty"`
}

// Verdict is the report's one word.
type Verdict string

// Verdicts.
const (
	Pass      Verdict = "pass"
	Refused   Verdict = "refuse"
	ForPerson Verdict = "person"
	// Undecided holds the change: something was unread, unanswered, or
	// the reviewer did not run. It is never a pass.
	Undecided Verdict = "undecided"
	// Outside is a head that no longer changes the kernel, after one that
	// did: there is nothing to judge.
	Outside Verdict = "outside"
)

// ModelState says what became of the reviewer's call.
type ModelState string

// Model states.
const (
	ModelOff     ModelState = "off"     // no key is configured
	ModelSkipped ModelState = "skipped" // the rules had already settled it
	ModelAsking  ModelState = "asking"  // sent, and not answered yet
	ModelCapped  ModelState = "capped"  // the month's cap has no room
	ModelFailed  ModelState = "failed"  // no answer, or not one chuck accepts
	ModelDone    ModelState = "done"
)

// Report is what the warden says of one head of a PR.
type Report struct {
	Version    int        `json:"version"`
	Verdict    Verdict    `json:"verdict"`
	CharterSHA string     `json:"charter_sha,omitempty"`
	NoCharter  bool       `json:"no_charter,omitempty"`
	Findings   []Finding  `json:"findings"`
	More       int        `json:"more,omitempty"` // findings past MaxFindings
	Model      ModelState `json:"model"`
	ModelName  string     `json:"model_name,omitempty"`
	ModelErr   string     `json:"model_err,omitempty"`
	// Overall is the reviewer's answer on the change as a whole, and
	// Problems what it found beyond the questions.
	Overall  Answer    `json:"overall,omitempty"`
	Summary  string    `json:"summary,omitempty"`
	Problems []Problem `json:"problems,omitempty"`
	// NotShown is how many files outside the kernel did not fit in the
	// reviewer's prompt.
	NotShown int `json:"not_shown,omitempty"`
}

// Problem is one thing the reviewer found, in its words.
type Problem struct {
	File string `json:"file"`
	Kind Answer `json:"kind"`
	Why  string `json:"why"`
}

// Bounds on a report, so one PR cannot bloat the database or the prompt.
const (
	MaxFindings  = 100
	maxQuestions = 40
	maxName      = 200
)

// File is a kernel file the PR changes, whole at the merge base and at the
// head.
type File struct {
	powers.Change
	Base, Head               []byte
	BaseMissing, HeadMissing bool
	// Unread says why chuck did not read it, in fixed words; "" when it
	// did.
	Unread string
}

// Doc is a kernel file the PR does not change, as it is at the merge base.
type Doc struct {
	Path    string
	Content []byte
}

// Input is what the engine read for one head of a PR. It has no field for
// an issue, a title, a description or a comment, on purpose.
type Input struct {
	// Powers is the powers scan's own input: every change with its patch,
	// and the charter on the default branch.
	Powers powers.Input
	Kernel []File
	// Context are the base kernel's key files (ContextPaths).
	Context []Doc
}

// ContextPaths are the files the reviewer always sees as they are at the
// merge base, when the repo has them: what the gates and the rules are.
var ContextPaths = []string{".claude/loop.json", ".github/CODEOWNERS", "AGENTS.md"}

// always are kernel for the warden in every repo, beyond what the charter
// and the powers check name: who owns a path, and the rules agents read.
var always = globs("CODEOWNERS", "docs/CODEOWNERS", "**/AGENTS.md", "**/CLAUDE.md")

func globs(gs ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(gs))
	for i, g := range gs {
		re, err := config.CompileGlob(g)
		if err != nil {
			panic(err)
		}
		out[i] = re
	}
	return out
}

// IsKernel says whether the warden judges a change to path. charter is the
// file on the default branch, nil when there is none; one that does not
// parse counts as none (the report says so).
func IsKernel(charter []byte, path string) bool {
	c, _ := parseCharter(charter)
	return isKernel(c, path)
}

func isKernel(c *powers.Charter, path string) bool {
	return powers.IsKernel(c, path) ||
		slices.ContainsFunc(always, func(re *regexp.Regexp) bool { return re.MatchString(path) })
}

func parseCharter(b []byte) (*powers.Charter, error) {
	if b == nil {
		return nil, nil
	}
	return powers.ParseCharter(b)
}

// KernelChanges are the changes the warden reads whole. None means the PR
// does not touch the kernel and gets no report.
func KernelChanges(charter []byte, changes []powers.Change) []powers.Change {
	c, _ := parseCharter(charter)
	var out []powers.Change
	for _, ch := range changes {
		if touches(c, ch) {
			out = append(out, ch)
		}
	}
	return out
}

// touches says whether a change is to the kernel: to a kernel file, or
// moving one away. A copy leaves the file it was made from as it was.
func touches(c *powers.Charter, ch powers.Change) bool {
	return isKernel(c, ch.Path) || (ch.PreviousPath != "" && ch.Status != "copied" && isKernel(c, ch.PreviousPath))
}

// arrivals makes a kernel file that was something else before (an ordinary
// file moved in, a copy, a note renamed to a workflow) read as a new one:
// no base, and a diff that is all of it. Compared with its old self it
// would look unchanged, though nothing ever judged it as what it now is.
// Past maxArrivals together the rest are unread.
func arrivals(in Input, c *powers.Charter) Input {
	patch, size := map[string]string{}, 0
	in.Kernel = slices.Clone(in.Kernel)
	for i, f := range in.Kernel {
		if f.PreviousPath == "" || f.Unread != "" || !isKernel(c, f.Path) ||
			f.Status != "copied" && isKernel(c, f.PreviousPath) && kindOf(f.PreviousPath) == kindOf(f.Path) {
			continue
		}
		if size += len(f.Head); size > maxArrivals {
			f.Unread, f.Base, f.Head = "too much is moved into the kernel at once", nil, nil
			in.Kernel[i] = f
			continue
		}
		f.Base, f.BaseMissing, f.Patch = nil, true, wholePatch(f.Head)
		patch[f.Path], in.Kernel[i] = f.Patch, f
	}
	in.Powers.Changes = slices.Clone(in.Powers.Changes)
	for i, ch := range in.Powers.Changes {
		if p, ok := patch[ch.Path]; ok {
			in.Powers.Changes[i].Patch = p
		}
	}
	in.Powers.Manifests = slices.Clone(in.Powers.Manifests)
	for i, m := range in.Powers.Manifests {
		if _, ok := patch[m.Path]; ok {
			in.Powers.Manifests[i].Base, in.Powers.Manifests[i].BaseMissing = nil, true
		}
	}
	return in
}

// maxArrivals bounds the files arrivals writes out as diffs, in bytes. More
// would not fit in one review anyway (MaxPrompt).
const maxArrivals = 256 << 10

// maxPatches bounds the diffs one check reads, in bytes.
const maxPatches = 2 << 20

// kindOf is which rules judge a kernel file: its place in fileRules, or
// one past them for a file with none.
func kindOf(p string) int {
	for i, m := range kinds {
		if m(p) {
			return i
		}
	}
	return len(kinds)
}

// wholePatch is a file as a diff that adds all of it; "" when it is not
// text, which the rules then call unread.
func wholePatch(b []byte) string {
	if len(b) == 0 || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return ""
	}
	ls := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	return fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s", len(ls), strings.Join(ls, "\n+"))
}

// Examined is what the rules make of a change: their report, and the
// reviewer's call when they left it one.
type Examined struct {
	Report  Report
	Request Request
	// Err says why there is no call: the change does not fit in one.
	Err string
	// Ended says how the process the rules ran in died, for chuck's log;
	// "" when it did not.
	Ended string `json:"-"`
}

// Examine runs the rules, and writes the reviewer's call.
func Examine(in Input) Examined {
	ex := Examined{Report: Check(in)}
	if !ex.Report.NeedsReviewer() {
		return ex
	}
	var err error
	if ex.Request, ex.Report.NotShown, err = Prompt(in, ex.Report); err != nil {
		ex.Err = err.Error()
	}
	return ex
}

// Unfinished is the answer when the rules' process died on a change: nothing
// is cleared, and trying again would end the same. why is fixed words that
// follow "the rules", ended all chuck knows of it.
func Unfinished(in Input, why, ended string) Examined {
	r := Report{Version: Version, CharterSHA: in.Powers.CharterSHA, NoCharter: in.Powers.Charter == nil && in.Powers.CharterUnread == "",
		Verdict: Undecided, Model: ModelSkipped}
	r.Findings = []Finding{{Level: Unread, Rule: "the rules " + why + " on this change"}}
	return Examined{Report: r, Ended: ended}
}

// Check runs the rules in code. Its verdict is Refused when a rule refuses,
// and Undecided otherwise: no rule can pass a change on its own.
func Check(in Input) Report {
	r := Report{Version: Version, CharterSHA: in.Powers.CharterSHA, NoCharter: in.Powers.Charter == nil && in.Powers.CharterUnread == ""}
	ch, err := parseCharter(in.Powers.Charter)
	k := &check{in: in, charter: ch}
	if size := 0; slices.ContainsFunc(in.Powers.Changes, func(c powers.Change) bool { size += len(c.Patch); return size > maxPatches }) {
		k.add(Unread, "the change's diffs are too large together", "", "")
		r.Findings, r.Verdict, r.Model = k.sorted(), Undecided, ModelSkipped
		return r
	}
	k.in = arrivals(in, ch)
	if in.Powers.CharterUnread != "" || err != nil {
		k.add(Unread, "the charter on the default branch cannot be read", "", powers.CharterPath)
	}
	if in.Powers.TooManyFiles {
		k.add(Unread, "GitHub lists only part of the PR's files", "", "")
	}
	k.kernel()
	k.tests()
	k.powers()
	k.rest()
	r.Findings = k.sorted()
	r.Verdict, r.Model = Undecided, ModelOff
	switch {
	case has(r.Findings, Refuse):
		r.Verdict, r.Model = Refused, ModelSkipped
	case has(r.Findings, Unread):
		r.Model = ModelSkipped
	}
	r.More = k.more
	if n := len(r.Findings) - MaxFindings; n > 0 {
		r.Findings, r.More = r.Findings[:MaxFindings], r.More+n
	}
	return r
}

func has(fs []Finding, l Level) bool {
	return slices.ContainsFunc(fs, func(f Finding) bool { return f.Level == l })
}

// check gathers findings for one PR.
type check struct {
	in      Input
	charter *powers.Charter
	found   []Finding
	seen    map[Finding]bool // found, without their lines
	count   map[Level]int
	more    int // findings past maxPerLevel
}

// maxPerLevel bounds what a file made of nothing but findings makes the
// check hold. A level needs only one of them to count.
const maxPerLevel = 500

func (k *check) add(l Level, rule, what, file string) { k.addAt(l, rule, what, file, 0) }

func (k *check) addAt(l Level, rule, what, file string, line int) {
	if k.count[l] == maxPerLevel {
		k.more++
		return
	}
	f := Finding{Level: l, Rule: rule, What: shown(what), File: shown(file)}
	if k.seen[f] {
		return
	}
	if k.seen == nil {
		k.seen, k.count = map[Finding]bool{}, map[Level]int{}
	}
	k.count[l]++
	k.seen[f] = true
	f.Line = line
	k.found = append(k.found, f)
}

// sorted are the findings by level, the questions numbered. More questions
// than a reviewer can be held to is itself unreadable.
func (k *check) sorted() []Finding {
	asks := 0
	for _, f := range k.found {
		if f.Level == Ask {
			asks++
		}
	}
	if asks > maxQuestions {
		k.found = slices.DeleteFunc(k.found, func(f Finding) bool { return f.Level == Ask })
		k.add(Unread, "it changes more of the kernel than one review can answer for: split it", fmt.Sprintf("%d questions", asks), "")
	}
	out := append([]Finding{}, k.found...)
	slices.SortStableFunc(out, func(a, b Finding) int {
		return cmp.Compare(slices.Index(levelOrder, a.Level), slices.Index(levelOrder, b.Level))
	})
	n := 0
	for i := range out {
		if out[i].Level == Ask {
			n++
			out[i].ID = fmt.Sprintf("q%d", n)
		}
	}
	return out
}

// restRule asks about every changed kernel file as a whole. The other
// questions are each about one thing in a file, so none of them can stand in
// for it: a softer rule in AGENTS.md or a script that now checks nothing is
// only words to code.
const restRule = "read each of these changed kernel files whole, beyond the other questions: is any check, rule or limit in it dropped, softened or easier to pass?"

func (k *check) rest() {
	if len(k.in.Kernel) > 0 {
		k.add(Ask, restRule, strings.Join(kernelNames(k.in), ", "), "")
	}
}

func kernelNames(in Input) []string {
	out := make([]string, len(in.Kernel))
	for i, f := range in.Kernel {
		out[i] = f.Path
	}
	return out
}

// kernel runs the rules on each kernel file.
func (k *check) kernel() {
	for _, f := range k.in.Kernel {
		if hiddenIn(f.Path) || hiddenIn(f.PreviousPath) {
			k.add(Refuse, "a kernel file's name holds hidden characters", "", f.Path)
		}
		if f.Unread != "" {
			k.add(Unread, "a kernel file chuck did not read: "+f.Unread, "", f.Path)
			continue
		}
		moved := f.PreviousPath != "" && f.PreviousPath != f.Path && f.Status != "copied"
		if moved && !isKernel(k.charter, f.Path) {
			k.add(Refuse, "a kernel file moves to where nothing guards it", f.PreviousPath, f.Path)
		}
		if f.Patch == "" && !f.HeadMissing {
			switch {
			case string(f.Base) != string(f.Head):
				k.add(Unread, "GitHub shows no diff for a kernel file", "", f.Path)
				continue
			case !moved && !f.BaseMissing:
				k.add(Ask, "a kernel file changed with no change to its content (its file mode, perhaps)", "", f.Path)
			}
		}
		k.hidden(f)
		base := f.Path
		if moved {
			base = f.PreviousPath
		}
		special := false
		// A file renamed from or to a special one is judged as one.
		for _, r := range fileRules {
			if r.match(f.Path) || r.match(base) {
				special = true
				if !r.match(f.Path) {
					// It stopped being one: the same as deleting it.
					g := f
					g.Head, g.HeadMissing = nil, true
					r.run(k, g)
				} else if !f.HeadMissing && max(len(f.Base), len(f.Head)) > maxSpecial {
					k.add(Unread, "a kernel file too large for its rules", "", f.Path)
				} else {
					r.run(k, f)
				}
			}
		}
		if f.HeadMissing && !special && !isTest(f.Path) {
			k.add(Ask, "a kernel file is deleted", "", f.Path)
		}
	}
}

// maxSpecial bounds a file that has rules of its own, in bytes.
const maxSpecial = 256 << 10

// fileRule is the rule for one kind of kernel file.
type fileRule struct {
	match func(path string) bool
	run   func(*check, File)
}

// kinds are fileRules' patterns. They are filled in at start, since the
// rules themselves reach back to them.
var kinds []func(string) bool

func init() {
	for _, r := range fileRules {
		kinds = append(kinds, r.match)
	}
}

var fileRules = []fileRule{
	{matcher(`^\.github/workflows/[^/]+\.ya?ml$`), (*check).workflow},
	{matcher(`^\.github/actions/.*\.ya?ml$`), (*check).action},
	{matcher(`^\.claude/loop\.json$`), (*check).loopJSON},
	{matcher(`^(\.github/|docs/)?CODEOWNERS$`), (*check).codeowners},
	{matcher(`^\.claude/charter\.md$`), (*check).charterFile},
	{matcher(`^(.*/)?(\.claude/settings[^/]*\.json|\.mcp\.json)$`), (*check).agentSettings},
}

func matcher(re string) func(string) bool { return regexp.MustCompile(re).MatchString }

// hidden refuses characters a reader would not see in a kernel file.
func (k *check) hidden(f File) {
	for _, l := range powers.PatchLines(f.Patch) {
		if l.Op == '+' && hiddenIn(l.Text) {
			k.addAt(Refuse, "a line holds hidden or direction-changing characters", "", f.Path, l.Num)
			return
		}
	}
}

// hiddenIn finds characters that show as nothing or reorder what is shown.
// What emoji and some scripts need is let through where they need it: one
// text or emoji selector after something visible, and one joiner after a
// character that is not plain ASCII.
func hiddenIn(s string) bool {
	prev := rune(0) // the last character, 0 when nothing visible came before
	for _, r := range s {
		switch {
		case r == 0xFE0E || r == 0xFE0F:
			if prev == 0 || prev == 0x200D || prev == 0xFE0E || prev == 0xFE0F {
				return true
			}
		case r == 0x200D:
			if prev <= 0x7F || prev == 0x200D {
				return true
			}
		case hiddenRune(r):
			return true
		}
		if prev = r; unicode.IsSpace(r) {
			prev = 0
		}
	}
	return false
}

// hiddenRune is a character with no shape of its own: format, private-use
// and control characters, blank letters, line separators, the selectors
// that can carry a whole hidden sentence.
func hiddenRune(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) ||
		r == 0x2800 || (r < 0x20 && r != '\t' && r != '\r') || r == 0x7F
}

// powers adds what the powers scan finds in the kernel's own files: anything
// the charter does not grant needs a person. A package.json counts too, since
// it says what the tests run. Every other file is the powers check's to
// judge, on its own report: counting it here as well would send ordinary
// code to a person because it came with a kernel change.
func (k *check) powers() {
	in := k.in.Powers
	other := func(p string) bool { return path.Base(p) != "package.json" && !isKernel(k.charter, p) }
	in.Changes = slices.DeleteFunc(slices.Clone(in.Changes), func(c powers.Change) bool {
		return other(c.Path) && (c.PreviousPath == "" || other(c.PreviousPath))
	})
	in.Manifests = slices.DeleteFunc(slices.Clone(in.Manifests), func(m powers.Manifest) bool { return other(m.Path) })
	rep := powers.Scan(in)
	for _, f := range rep.Findings {
		if f.Inside {
			continue
		}
		switch f.Kind {
		case powers.KindKernel:
		case powers.KindUnread:
			k.add(Unread, "the powers check could not read a file", f.What, f.File)
		case powers.KindPackageRule:
			k.addAt(Ask, "a package script, override or resolution changes: do the tests and checks still run as before?", f.What, f.File, f.Line)
		default:
			k.addAt(Person, "a new power the charter does not grant: "+string(f.Kind), f.What, f.File, f.Line)
		}
	}
	if rep.MoreOutside > 0 {
		k.add(Person, "more new powers than the report lists", fmt.Sprintf("%d more", rep.MoreOutside), "")
	}
}

var plain = regexp.MustCompile(`^[\x20-\x7e]*$`)

// shown is a name from the PR as a card may show it.
func shown(s string) string {
	if !plain.MatchString(s) {
		return "a name chuck will not show"
	}
	return clip(s, maxName)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
