package powers

import (
	"cmp"
	"hash/maphash"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Version is the scanner's version. A report made by another version is
// made again, so a better scanner re-reads every open PR.
const Version = 2

// Kind is what a finding says the change can newly do.
type Kind string

// The kinds of power, in the order a card lists them.
const (
	KindDestructive   Kind = "destructive-migration"
	KindSend          Kind = "send"
	KindHost          Kind = "host"
	KindFrame         Kind = "frame"
	KindEnv           Kind = "env"
	KindScope         Kind = "scope"
	KindDependency    Kind = "dependency"
	KindInstallScript Kind = "install-script"
	KindTrigger       Kind = "trigger"
	// KindPackageRule is a change to package.json's scripts, or an
	// overrides or resolutions entry: never inside a charter.
	KindPackageRule Kind = "package-rule"
	KindUnread      Kind = "unread"
	KindKernel      Kind = "kernel"
)

var kindOrder = []Kind{KindDestructive, KindSend, KindHost, KindFrame, KindEnv, KindScope,
	KindDependency, KindInstallScript, KindPackageRule, KindTrigger, KindUnread, KindKernel}

// Finding is one power the change adds. What is the host, name, package,
// provider, cron, route or path, and holds only characters its kind allows
// (shownAs): anything else is replaced with fixed words, so text a builder
// wrote reaches the dashboard only as a name.
type Finding struct {
	Kind   Kind   `json:"kind"`
	What   string `json:"what"`
	File   string `json:"file,omitempty"`
	Line   int    `json:"line,omitempty"` // in the PR's version of File
	Note   string `json:"note,omitempty"` // fixed words from this package
	Inside bool   `json:"inside"`
	// never is a finding no charter entry can grant: code from outside
	// the registry, a replace, the repo's own install script.
	never bool
}

// Verdict is the report's one word.
type Verdict string

// Verdicts.
const (
	// Inside: every power the change adds, if any, is in the charter.
	VerdictInside Verdict = "inside"
	// Outside: at least one power the change adds is not.
	VerdictOutside Verdict = "outside"
	// Kernel: the only thing outside is an edit to kernel files.
	VerdictKernel Verdict = "kernel"
	// NoCharter: the repo has no charter on its default branch.
	VerdictNoCharter Verdict = "no-charter"
	// BadCharter: the repo's charter could not be read.
	VerdictBadCharter Verdict = "bad-charter"
)

// Report is what the check says of one head of a PR.
type Report struct {
	Version    int       `json:"version"`
	Verdict    Verdict   `json:"verdict"`
	CharterSHA string    `json:"charter_sha,omitempty"`
	CharterErr string    `json:"charter_err,omitempty"`
	MinAgeDays int       `json:"min_age_days,omitempty"`
	Findings   []Finding `json:"findings"`
	// More is how many findings past MaxFindings were left out, and
	// MoreOutside how many of those are outside the charter (not kernel).
	// The verdict counts them all.
	More        int `json:"more,omitempty"`
	MoreOutside int `json:"more_outside,omitempty"`
	// Ended says how the process the scan ran in died, for chuck's log; ""
	// when it did not.
	Ended string `json:"-"`
}

// MaxFindings bounds the findings a report keeps, so one PR cannot bloat
// the database or the inbox.
const MaxFindings = 200

// Change is one file a PR changes, as GitHub lists it.
type Change struct {
	Path, PreviousPath, Status string
	// Patch is GitHub's unified diff of the file; "" when GitHub showed
	// none (a binary file, or one too large).
	Patch string
	// Lines is how many lines GitHub counts as added or removed, shown
	// or not. Only the warden (#200) reads it.
	Lines int
}

// Manifest is a dependency or platform file read whole at the PR's base and
// head, since a patch's few lines of context cannot say which block a line
// is in.
type Manifest struct {
	Path       string
	Base, Head []byte
	// BaseMissing and HeadMissing mean the file does not exist there.
	BaseMissing, HeadMissing bool
	// Err is set when chuck did not read it (over the scan's limit); the
	// scan says so. A read that failed is not a report: the engine tries
	// again on the next tick.
	Err string
	// TooLarge is a file GitHub would not return inline (over 1 MB).
	TooLarge bool
}

// Input is what the engine read for one head of a PR.
type Input struct {
	Changes []Change
	// TooManyFiles is a PR GitHub lists only part of.
	TooManyFiles bool
	Manifests    []Manifest
	// Charter is the file at CharterPath on the default branch; nil when
	// there is none. CharterSHA is its blob sha.
	Charter    []byte
	CharterSHA string
	// CharterUnread says, in fixed words, why a charter that is there could
	// not be read: too large, or not a plain file. "" when it was read or
	// there is none.
	CharterUnread string
}

// manifestNames are the files read whole: their base name.
var manifestNames = map[string]bool{
	"package.json": true, "go.mod": true, "requirements.txt": true,
	"wrangler.json": true, "wrangler.jsonc": true,
}

// IsManifest says whether the engine should read a changed file whole.
func IsManifest(p string) bool {
	return manifestNames[path.Base(p)] && !strings.Contains("/"+p, "/node_modules/")
}

// Unfinished is the report when the scan's process died on a change: it
// clears nothing. why is fixed words that follow "the check", ended all
// chuck knows of it.
func Unfinished(in Input, why, ended string) Report {
	r := Report{Version: Version, CharterSHA: in.CharterSHA, Verdict: VerdictOutside, Ended: ended,
		Findings: []Finding{{Kind: KindUnread, What: wholePR, Note: "the check " + why + " on it"}}}
	switch {
	case in.CharterUnread != "":
		r.Verdict, r.CharterErr = VerdictBadCharter, in.CharterUnread
	case in.Charter == nil:
		r.Verdict = VerdictNoCharter
	}
	return r
}

const wholePR = "the whole PR"

// Scan judges one head of a PR.
func Scan(in Input) Report {
	r := Report{Version: Version, CharterSHA: in.CharterSHA}
	var ch *Charter
	if in.CharterUnread != "" {
		r.Verdict, r.CharterErr = VerdictBadCharter, in.CharterUnread
	} else if in.Charter == nil {
		r.Verdict = VerdictNoCharter
	} else if c, err := ParseCharter(in.Charter); err != nil {
		r.Verdict, r.CharterErr = VerdictBadCharter, clip(err.Error(), 600)
	} else {
		ch, r.MinAgeDays = c, c.MinAgeDays
	}
	s := &scan{charter: ch, plainVars: map[string]bool{}, removed: map[string]map[string]bool{}}
	for _, m := range in.Manifests {
		s.manifest(m)
	}
	for _, c := range in.Changes {
		s.removedOf(c)
	}
	for _, c := range in.Changes {
		s.change(c)
	}
	if in.TooManyFiles {
		s.add(Finding{Kind: KindUnread, What: wholePR, Note: "GitHub lists at most 3000 files"})
	}
	r.Findings = s.findings()
	if r.Verdict == "" {
		if r.Verdict = verdictOf(r.Findings); s.moreOutside > 0 {
			r.Verdict = VerdictOutside
		}
	}
	r.More, r.MoreOutside = s.more, s.moreOutside
	if len(r.Findings) > MaxFindings {
		for _, f := range r.Findings[MaxFindings:] {
			if !f.Inside && f.Kind != KindKernel {
				r.MoreOutside++
			}
		}
		r.More += len(r.Findings) - MaxFindings
		r.Findings = r.Findings[:MaxFindings]
	}
	return r
}

func verdictOf(fs []Finding) Verdict {
	kernel := false
	for _, f := range fs {
		if f.Inside {
			continue
		}
		if f.Kind != KindKernel {
			return VerdictOutside
		}
		kernel = true
	}
	if kernel {
		return VerdictKernel
	}
	return VerdictInside
}

// scan gathers findings for one PR.
type scan struct {
	charter *Charter
	// plainVars are config values the platform files declare: reading one
	// is not reading a secret.
	plainVars map[string]bool
	// removed are, by kind, what the PR's removed lines already had: a
	// host or name that only moved is not new.
	removed map[string]map[string]bool
	found   []Finding
	// seen is where in found each kind and raw What is, or left of its
	// weight when it was not kept. A file made for it can hold a finding
	// every two bytes, so it holds only hashes, with a seed no file can know.
	seen map[uint64]int
	seed maphash.Seed
	// held counts the kept findings by rank.
	held map[rank]int
	// more are the findings not kept, and moreOutside those of them the
	// charter does not allow, kernel edits aside.
	more, moreOutside int
}

// left stands in seen for a finding of a weight that was not kept.
func left(weight int) int { return -1 - weight }

// rank is where a finding stands on a card: what the charter does not
// allow, then kernel edits, then the rest, each by kind and, within one,
// what no charter can allow first.
type rank struct{ class, kind, grantable int }

func rankOf(f Finding) rank {
	r := rank{kind: slices.Index(kindOrder, f.Kind), grantable: 1}
	switch {
	case f.Inside:
		r.class = 2
	case f.Kind == KindKernel:
		r.class = 1
	}
	if f.never {
		r.grantable = 0
	}
	return r
}

// weight is how much a person needs to see a finding: least what the
// charter allows, most what no charter can.
func (f Finding) weight() int {
	switch {
	case f.never:
		return 2
	case !f.Inside:
		return 1
	}
	return 0
}

// add keeps one finding of each kind and what: the first of the weightiest,
// so that an allowed one never hides one that is not, nor a new package
// the fork it is replaced with. It keeps MaxFindings of each rank, more
// than a report can ever show of one.
func (s *scan) add(f Finding) {
	f.What = clip(f.What, maxEntry)
	f.Inside = !f.never && s.charter.allows(f)
	if s.seen == nil {
		s.seen, s.held, s.seed = map[uint64]int{}, map[rank]int{}, maphash.MakeSeed()
	}
	// leave counts a finding that is not kept (by 1), or one that no longer
	// is left out (by -1).
	leave := func(weight, by int) {
		s.more += by
		if weight > 0 && f.Kind != KindKernel {
			s.moreOutside += by
		}
	}
	key := maphash.String(s.seed, string(f.Kind)+"\x00"+f.What)
	at, seen := s.seen[key]
	kept := seen && at >= 0
	if seen {
		was := -1 - at
		if kept {
			was = s.found[at].weight()
		}
		if f.weight() <= was {
			return
		}
		if !kept {
			leave(was, -1)
		}
	}
	r := rankOf(f)
	if !kept && s.held[r] >= MaxFindings {
		s.seen[key] = left(f.weight())
		leave(f.weight(), 1)
		return
	}
	s.held[r]++
	f.What = shownAs(f.Kind, f.What)
	if f.File != "" && !pathRe.MatchString(f.File) {
		f.File = unshown
	}
	if kept {
		s.held[rankOf(s.found[at])]--
		s.found[at] = f
		return
	}
	s.seen[key] = len(s.found)
	s.found = append(s.found, f)
}

// unshown stands in for a What its kind does not allow.
const unshown = "a name chuck will not show"

var (
	scopeRe = regexp.MustCompile(`^[A-Za-z0-9._:/+-]+$`)
	sendRe  = regexp.MustCompile(`^[a-z0-9-]+$`)
	cronRe  = regexp.MustCompile(`^[0-9A-Za-z*/,?#-]+( [0-9A-Za-z*/,?#-]+){4,5}$`)
	routeRe = regexp.MustCompile(`^[A-Za-z0-9.*/_:%-]+$`)
	pathRe  = regexp.MustCompile(`^[\x20-\x7e]+$`)
	ruleRe  = regexp.MustCompile(`^[A-Za-z0-9@._:/*>^~=+-]+$`)
)

// shownAs is what the card may show for a finding's What: the name when
// its kind allows every character of it, else fixed words.
func shownAs(k Kind, what string) string {
	var ok bool
	switch k {
	case KindHost, KindFrame:
		ok = hostRe.MatchString(what) || ipHost.MatchString(what)
	case KindEnv:
		ok = envRe.MatchString(what)
	case KindScope:
		ok = scopeRe.MatchString(what)
	case KindSend:
		ok = sendRe.MatchString(what)
	case KindDependency, KindInstallScript:
		ok = pkgRe.MatchString(what)
	case KindTrigger:
		ok = cronRe.MatchString(what) || routeRe.MatchString(what)
	case KindPackageRule:
		ok = ruleRe.MatchString(what)
	default: // paths, tables and fixed words
		ok = pathRe.MatchString(what)
	}
	if !ok {
		return unshown
	}
	return what
}

// findings are the scan's findings in card order.
func (s *scan) findings() []Finding {
	out := append([]Finding{}, s.found...)
	slices.SortStableFunc(out, func(a, b Finding) int {
		x, y := rankOf(a), rankOf(b)
		return cmp.Or(cmp.Compare(x.class, y.class), cmp.Compare(x.kind, y.kind), cmp.Compare(x.grantable, y.grantable))
	})
	return out
}

func (s *scan) wasRemoved(kind Kind, what string) bool { return s.removed[string(kind)][what] }

func (s *scan) markRemoved(kind Kind, what string) {
	if s.removed[string(kind)] == nil {
		s.removed[string(kind)] = map[string]bool{}
	}
	s.removed[string(kind)][what] = true
}

// fileClass says how much of a file the line scanners read.
type fileClass int

const (
	classCode     fileClass = iota
	classConfig             // json, toml, yaml: also bare hosts
	classDoc                // prose: nothing but a kernel edit
	classLock               // lockfiles: install scripts only
	classVendored           // vendored skills: kernel only
)

var (
	docExt    = map[string]bool{".md": true, ".mdx": true, ".markdown": true, ".txt": true, ".rst": true, ".adoc": true}
	configExt = map[string]bool{".json": true, ".jsonc": true, ".json5": true, ".toml": true, ".yaml": true, ".yml": true}
	lockNames = map[string]bool{"package-lock.json": true, "npm-shrinkwrap.json": true, "yarn.lock": true,
		"pnpm-lock.yaml": true, "bun.lock": true, "bun.lockb": true, "go.sum": true, "Cargo.lock": true,
		"poetry.lock": true, "Pipfile.lock": true, "composer.lock": true, "Gemfile.lock": true, "uv.lock": true}
	binaryExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true,
		".svgz": true, ".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true, ".pdf": true,
		".zip": true, ".gz": true, ".tgz": true, ".mp3": true, ".mp4": true, ".webm": true, ".wasm": true, ".lockb": true}
)

func classOf(p string) fileClass {
	base := path.Base(p)
	ext := strings.ToLower(path.Ext(p))
	switch {
	case lockNames[base]:
		return classLock
	case strings.HasPrefix(p, ".claude/skills/"):
		return classVendored
	case docExt[ext], strings.HasPrefix(p, "docs/"), base == "LICENSE", base == "CHANGELOG":
		return classDoc
	case configExt[ext]:
		return classConfig
	}
	return classCode
}

func isWranglerTOML(p string) bool { return path.Base(p) == "wrangler.toml" }

// isMigration says whether a file is a database migration.
func isMigration(p string) bool {
	return strings.HasSuffix(strings.ToLower(p), ".sql") || strings.Contains("/"+p, "/migrations/")
}

// hunk is "@@ -a,b +c,d @@".
var hunkRe = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

// line is one line of a patch: added, removed or context, with its line
// number in the PR's version (0 for a removed line).
type line struct {
	op   byte // '+', '-' or ' '
	text string
	num  int
	// first is whether it starts a hunk: the lines before it in the patch
	// are not next to it in the file.
	first bool
}

func patchLines(patch string) []line {
	var out []line
	num, first := 0, true
	add := func(op byte, text string, num int) {
		out = append(out, line{op, text, num, first})
		first = false
	}
	for raw := range strings.SplitSeq(patch, "\n") {
		if m := hunkRe.FindStringSubmatch(raw); m != nil {
			num, _ = strconv.Atoi(m[1])
			first = true
			continue
		}
		if raw == "" {
			continue
		}
		switch raw[0] {
		case '+':
			add('+', raw[1:], num)
			num++
		case '-':
			add('-', raw[1:], 0)
		case ' ':
			add(' ', raw[1:], num)
			num++
		}
	}
	return out
}

// removedOf records what a file's removed lines held.
func (s *scan) removedOf(c Change) {
	if isWranglerTOML(c.Path) {
		s.wranglerTOMLVars(patchLines(c.Patch))
	}
	cl := classOf(c.Path)
	if cl == classDoc || cl == classLock || cl == classVendored {
		return
	}
	for _, l := range patchLines(c.Patch) {
		// A removed comment is not a power the code had.
		if l.op != '-' || l.text == "" || isComment(c.Path, l.text) {
			continue
		}
		for _, h := range hostsIn(l.text, cl == classConfig) {
			s.markRemoved(KindHost, h)
			s.markRemoved(KindFrame, h)
		}
		for _, n := range envReads(l.text) {
			s.markRemoved(KindEnv, n)
		}
		for _, p := range sendsIn(l.text) {
			s.markRemoved(KindSend, p)
		}
		for _, sc := range scopesIn(l.text) {
			s.markRemoved(KindScope, sc)
		}
	}
}

// change scans one changed file.
func (s *scan) change(c Change) {
	for _, p := range []string{c.Path, c.PreviousPath} {
		if p != "" && isKernel(s.charter, p) {
			s.add(Finding{Kind: KindKernel, What: c.Path, File: c.Path, Note: kernelNote(c.Status)})
			break
		}
	}
	cl := classOf(c.Path)
	if isMigration(c.Path) || isMigration(c.PreviousPath) {
		s.migration(c)
		return
	}
	if c.Status == "removed" || cl == classDoc || cl == classVendored {
		return
	}
	if c.Patch == "" {
		// A lockfile chuck reads for install scripts is unread without its
		// diff (GitHub leaves out a large one); the others say nothing.
		readLock := cl == classLock && scriptLocks[path.Base(c.Path)]
		if !binaryExt[strings.ToLower(path.Ext(c.Path))] && !IsManifest(c.Path) && (cl != classLock || readLock) && c.Status != "renamed" {
			s.add(Finding{Kind: KindUnread, What: c.Path, File: c.Path, Note: "GitHub showed no diff for it"})
		}
		return
	}
	lines := patchLines(c.Patch)
	if cl == classLock {
		s.lockfile(c.Path, lines)
		return
	}
	if isWranglerTOML(c.Path) {
		s.wranglerTOML(c.Path, lines)
	}
	csp := false
	for _, l := range lines {
		if l.op == '-' || l.text == "" {
			continue
		}
		onCSP := cspLine.MatchString(l.text)
		if l.op == ' ' {
			csp = cspState(csp, onCSP, l.text)
			continue
		}
		inCSP := csp || onCSP
		csp = cspState(csp, onCSP, l.text)
		if isComment(c.Path, l.text) {
			// A comment calls nothing: a docs link there is not a host.
			continue
		}
		for _, h := range hostsIn(l.text, cl == classConfig) {
			k := KindHost
			if inCSP {
				k = KindFrame
			}
			if !s.wasRemoved(k, h) {
				s.add(Finding{Kind: k, What: h, File: c.Path, Line: l.num})
			}
		}
		if cl == classCode {
			for _, n := range envReads(l.text) {
				if !s.plainVars[n] && !commonEnv[n] && !s.wasRemoved(KindEnv, n) {
					s.add(Finding{Kind: KindEnv, What: n, File: c.Path, Line: l.num, Note: "read in code"})
				}
			}
			for _, p := range sendsIn(l.text) {
				if !s.wasRemoved(KindSend, p) {
					s.add(Finding{Kind: KindSend, What: p, File: c.Path, Line: l.num})
				}
			}
		}
		for _, sc := range scopesIn(l.text) {
			if !s.wasRemoved(KindScope, sc) {
				s.add(Finding{Kind: KindScope, What: sc, File: c.Path, Line: l.num})
			}
		}
	}
}

func kernelNote(status string) string {
	switch status {
	case "added":
		return "added"
	case "removed":
		return "removed"
	case "renamed":
		return "renamed"
	}
	return "changed"
}

// isComment says whether a line of file p is only a comment, in the
// comment styles of p's language: # only where the language uses it (in
// JavaScript it starts a private field), and a block comment only when no
// code follows its close on the line.
func isComment(p, text string) bool {
	t := strings.TrimSpace(text)
	switch {
	case strings.HasPrefix(t, "//"):
		return true
	case strings.HasPrefix(t, "#"):
		return hashComments[strings.ToLower(path.Ext(p))] || hashComments[path.Base(p)]
	case strings.HasPrefix(t, "/*"):
		return closesAtEnd(t[2:], "*/")
	case strings.HasPrefix(t, "<!--"):
		return closesAtEnd(t[4:], "-->")
	case t == "*" || strings.HasPrefix(t, "* "):
		return closesAtEnd(t[1:], "*/")
	}
	return false
}

// closesAtEnd says whether rest holds no close, or nothing after it.
func closesAtEnd(rest, end string) bool {
	i := strings.Index(rest, end)
	return i < 0 || strings.TrimSpace(rest[i+len(end):]) == ""
}

// scriptLocks are the lockfiles the scan reads for install scripts.
var scriptLocks = map[string]bool{"package-lock.json": true, "npm-shrinkwrap.json": true, "pnpm-lock.yaml": true}

// hashComments are the extensions (and names) of files where # starts a
// comment.
var hashComments = map[string]bool{
	".py": true, ".sh": true, ".bash": true, ".zsh": true, ".rb": true, ".pl": true, ".r": true,
	".toml": true, ".yaml": true, ".yml": true, ".tf": true, ".ini": true, ".cfg": true, ".conf": true,
	".env": true, ".mk": true, "Dockerfile": true, "Makefile": true, ".dockerignore": true, ".gitignore": true,
}

// cspLine is a line naming a CSP directive that loads or frames a host.
var cspLine = regexp.MustCompile(`(?i)\b(?:default|script|style|img|font|connect|media|object|frame|child|worker|manifest|prefetch)-?src\b|\bframe-?ancestors\b|\bform-?action\b`)

// cspState carries a CSP directive across the lines of a list it opens:
// a directive line with more [ than ] starts one, a line closing it ends it.
func cspState(in, onCSP bool, text string) bool {
	open := strings.Count(text, "[") - strings.Count(text, "]")
	switch {
	case onCSP && open > 0:
		return true
	case in && open < 0:
		return false
	}
	return in
}
