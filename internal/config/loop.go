package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/showmethebots/chuck/internal/egress"
)

// LoopFile is where a consumer repo keeps its loop config.
const LoopFile = ".claude/loop.json"

// Default wall clocks from the spec, used when loop.json leaves a stage out.
var defaultWallClock = map[Stage]time.Duration{
	StageValidate: 60 * time.Minute,
}

const defaultWallClockOther = 30 * time.Minute

// alwaysRisk are risk paths in every repo whatever loop.json says: the loop
// config itself and the workflows and rulesets around it. Listing them in
// loop.json is allowed and changes nothing; leaving them out cannot turn
// them off.
var alwaysRisk = []string{".claude/**", ".github/**"}

// Loop is a repo's .claude/loop.json.
type Loop struct {
	DefaultBranch string `json:"default_branch"`
	WIPLimit      int    `json:"wip_limit"`
	MergeMethod   string `json:"merge_method"`
	AutoAdvance   bool   `json:"auto_advance"`
	// AutoMerge lets chuck merge a cleanly reviewed PR with no human when
	// nothing holds it (loop.holds): no risk path, a review comment that
	// says "No issues found" at the head, every review skill run, no check
	// already failed. Off, every merge waits for a human's approval.
	AutoMerge   bool              `json:"auto_merge"`
	AutoPromote bool              `json:"auto_promote"`
	Ratchet     bool              `json:"ratchet"`
	Limits      Limits            `json:"limits"`
	Models      map[string]string `json:"models"`
	MaxTurns    map[string]int    `json:"max_turns"`
	Machines    map[string]string `json:"machines"`
	RiskPaths   []string          `json:"risk_paths"`
	Deploy      Deploy            `json:"deploy"`
	Validate    ValidateConfig    `json:"validate"`
	// Egress is the hosts this repo's workers may reach beyond the ones
	// chuck always allows (itself, GitHub, and for validate the dev URL's
	// host): package registries, CDNs the dev app loads, browser
	// downloads. An entry is a host name, "*.domain" (subdomains only), or
	// either with ":port"; without a port it allows 80 and 443.
	Egress []string `json:"egress"`
	// Builders names the builder Apps in config/chuck.yaml that build in
	// this repo (#73). A repo with none holds approved work unstaffed.
	Builders []string `json:"builders"`
	// Labels pins the labels a builder counts, "builder:<name>" and
	// "priority:p0" to "priority:p3", to their numeric GitHub ids (#115).
	// Optional: minions reads it, chuck only checks its shape.
	Labels map[string]int64 `json:"labels"`

	risk []*regexp.Regexp
	// mergeOnly is set by ParseLoop when the file has neither "deploy" nor
	// "validate" (#89): the repo auto-deploys from its default branch through
	// its own CI, so chuck ends an item at done on the merge and never
	// enters merged. A Loop that did not come from ParseLoop is never
	// merge-only.
	mergeOnly bool
}

// MergeOnly reports whether this repo has no deploy or validate stage: a
// merged PR is done, with no dev deploy, validation, promotion or ratchet.
func (l *Loop) MergeOnly() bool { return l.mergeOnly }

// Limits caps attempts, rounds and time.
type Limits struct {
	ReviewRounds int                 `json:"review_rounds"`
	StaleHours   int                 `json:"stale_hours"`
	WallClock    map[string]Duration `json:"wall_clock"`
}

// Deploy names the repo's deploy workflows and dev environment.
type Deploy struct {
	DevURL       string `json:"dev_url"`
	DevWorkflow  string `json:"dev_workflow"`
	ProdWorkflow string `json:"prod_workflow"`
}

// ValidateConfig is what the validator runs.
type ValidateConfig struct {
	Setup      string   `json:"setup"`
	E2ECommand string   `json:"e2e_command"`
	Smoke      []string `json:"smoke"`
}

var (
	mergeMethods = map[string]bool{"MERGE": true, "SQUASH": true, "REBASE": true}
	machineRe    = regexp.MustCompile(`^(shared|performance)-cpu-[0-9]+x:[0-9]+$`)
	// e2eRe is what validate.e2e_command may start with: the two of
	// validate's Bash tools that run tests. The schema's pattern matches it.
	e2eRe    = regexp.MustCompile(`^(npx playwright|node)( |$)`)
	modelRe  = regexp.MustCompile(`^claude-[a-z0-9-]+$`)
	branchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	// labelRe is the label names "labels" may pin; the schema's agrees.
	labelRe = regexp.MustCompile(`^(builder:[a-z][a-z0-9-]{0,39}|priority:p[0-3])$`)
	// egressRe is the shape of an egress entry, the same as the schema's
	// pattern; egress.ParseAllowlist then checks the port's range.
	egressRe = regexp.MustCompile(`^(\*\.[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+|[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)\.?(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?$`)
)

// MaxEgress caps loop.json's egress list; the schema's maxItems agrees.
const MaxEgress = 100

// CheckGlob says why g cannot be a risk_paths entry.
func CheckGlob(g string) error {
	_, err := compileGlob(g)
	return err
}

// IsModel reports whether m has the shape of a Claude model id.
func IsModel(m string) bool { return modelRe.MatchString(m) }

// ParseLoop decodes loop.json strictly and reports every problem at once.
// A repo whose file fails here shows as "config invalid" and launches
// nothing.
func ParseLoop(b []byte) (*Loop, error) {
	if err := checkJSONKeys(b, reflect.TypeOf(Loop{})); err != nil {
		return nil, fmt.Errorf("%s: %w", LoopFile, err)
	}
	var l Loop
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("%s: %w", LoopFile, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: trailing data after the object", LoopFile)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, fmt.Errorf("%s: %w", LoopFile, err)
	}
	_, hasDeploy := top["deploy"]
	_, hasValidate := top["validate"]
	if err := l.validate(hasDeploy, hasValidate); err != nil {
		return nil, err
	}
	return &l, nil
}

func (l *Loop) validate(hasDeploy, hasValidate bool) error {
	var p problems
	if l.DefaultBranch == "" || !branchRe.MatchString(l.DefaultBranch) {
		p.add("default_branch: required, a branch name")
	}
	if l.WIPLimit < 1 {
		p.add("wip_limit: at least 1")
	}
	if !mergeMethods[l.MergeMethod] {
		p.add("merge_method: want MERGE, SQUASH or REBASE, got %q", l.MergeMethod)
	}
	if l.Limits.ReviewRounds < 1 {
		p.add("limits.review_rounds: at least 1")
	}
	if l.Limits.StaleHours < 1 {
		p.add("limits.stale_hours: at least 1")
	}
	for k, d := range l.Limits.WallClock {
		checkStageKey(&p, "limits.wall_clock", k)
		if d <= 0 {
			p.add("limits.wall_clock.%s: above zero", k)
		}
	}

	requireDefault(&p, "models", keys(l.Models))
	for k, m := range l.Models {
		checkStageKey(&p, "models", k)
		if !modelRe.MatchString(m) {
			p.add("models.%s: want a Claude model id, got %q", k, m)
		}
	}
	requireDefault(&p, "max_turns", keys(l.MaxTurns))
	for k, n := range l.MaxTurns {
		checkStageKey(&p, "max_turns", k)
		if n < 1 {
			p.add("max_turns.%s: at least 1", k)
		}
	}
	requireDefault(&p, "machines", keys(l.Machines))
	for k, m := range l.Machines {
		checkStageKey(&p, "machines", k)
		if !machineRe.MatchString(m) {
			p.add("machines.%s: want a Fly size like \"shared-cpu-2x:2048\", got %q", k, m)
		}
	}

	for _, g := range append(append([]string(nil), alwaysRisk...), l.RiskPaths...) {
		re, err := compileGlob(g)
		if err != nil {
			p.add("risk_paths: %v", err)
			continue
		}
		l.risk = append(l.risk, re)
	}

	switch {
	case !hasDeploy && !hasValidate:
		// Merge-only (#89): nothing to deploy to or validate against, so
		// nothing past the merge can run, and a flag for it is a mistake.
		l.mergeOnly = true
		if l.Ratchet {
			p.add("ratchet: needs deploy and validate, which this file leaves out")
		}
		if l.AutoPromote {
			p.add("auto_promote: needs deploy and validate, which this file leaves out")
		}
	case hasDeploy != hasValidate:
		p.add("deploy and validate: give both or neither (neither makes the repo merge-only)")
		if hasDeploy {
			l.validateDeploy(&p)
		} else {
			l.validateValidate(&p)
		}
	default:
		l.validateDeploy(&p)
		l.validateValidate(&p)
	}
	if len(l.Egress) > MaxEgress {
		p.add("egress: at most %d entries, got %d", MaxEgress, len(l.Egress))
	}
	for i, e := range l.Egress {
		if !egressRe.MatchString(e) {
			p.add("egress[%d]: want a host name, \"*.domain\", or either with \":port\", got %q", i, e)
		} else if _, err := egress.ParseAllowlist([]string{e}); err != nil {
			p.add("egress[%d]: %v", i, err)
		} else if base, ok := publicWildcard(e); ok {
			p.add("egress[%d]: %q covers every tenant of %s, a public suffix anyone can register under; list exact host names instead", i, e, base)
		}
	}
	if len(l.Builders) > MaxBuilders {
		p.add("builders: at most %d, got %d", MaxBuilders, len(l.Builders))
	}
	seenBuilder := map[string]bool{}
	for i, b := range l.Builders {
		if !builderNameRe.MatchString(b) {
			p.add("builders[%d]: want a builder's name from config/chuck.yaml, got %q", i, b)
		} else if seenBuilder[b] {
			p.add("builders[%d]: %q is listed twice", i, b)
		}
		seenBuilder[b] = true
	}
	names := keys(l.Labels)
	slices.Sort(names)
	pinned := map[int64]string{}
	for _, name := range names {
		id := l.Labels[name]
		if !labelRe.MatchString(name) {
			p.add("labels: want \"builder:<name>\" or \"priority:p0\" to \"priority:p3\", got %q", name)
		}
		if id < 1 {
			p.add("labels.%s: want the label's numeric id", name)
		} else if other, ok := pinned[id]; ok {
			p.add("labels.%s: same id as %s", name, other)
		} else {
			pinned[id] = name
		}
	}
	return p.err()
}

// publicWildcard reports whether e is a wildcard over a public suffix,
// private section included ("*.co.uk", "*.github.io", "*.cloudfront.net"):
// anyone can get a host there, so the entry would let a worker reach a
// host an attacker controls. A wildcard over one owner's domain
// ("*.example.com", "*.myapp.github.io") is fine.
func publicWildcard(e string) (string, bool) {
	if !strings.HasPrefix(e, "*.") {
		return "", false
	}
	base := strings.TrimPrefix(e, "*.")
	if i := strings.LastIndexByte(base, ':'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".")
	suffix, _ := publicsuffix.PublicSuffix(base)
	return base, suffix == base
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func checkStageKey(p *problems, field, k string) {
	if k != "default" && !validStage(Stage(k)) {
		p.add("%s.%s: not a stage; want default, intake, review or validate", field, k)
	}
}

func requireDefault(p *problems, field string, ks []string) {
	for _, k := range ks {
		if k == "default" {
			return
		}
	}
	p.add("%s.default: required", field)
}

// ModelFor is the model a stage runs on.
func (l *Loop) ModelFor(s Stage) string {
	if m, ok := l.Models[string(s)]; ok {
		return m
	}
	return l.Models["default"]
}

// MaxTurnsFor is the stage's --max-turns.
func (l *Loop) MaxTurnsFor(s Stage) int {
	if n, ok := l.MaxTurns[string(s)]; ok {
		return n
	}
	return l.MaxTurns["default"]
}

// MachineFor is the stage's Fly Machine size.
func (l *Loop) MachineFor(s Stage) string {
	if m, ok := l.Machines[string(s)]; ok {
		return m
	}
	return l.Machines["default"]
}

// WallClockFor is how long a stage's worker may run: the stage's own entry,
// else loop.json's default, else the spec's default for the stage (build
// 90m, validate 60m, others 30m), never above ceiling.
func (l *Loop) WallClockFor(s Stage, ceiling time.Duration) time.Duration {
	d, ok := l.Limits.WallClock[string(s)]
	if !ok {
		d, ok = l.Limits.WallClock["default"]
	}
	if !ok {
		d = Duration(defaultWallClockOther)
		if v := defaultWallClock[s]; v > 0 {
			d = Duration(v)
		}
	}
	if ceiling > 0 && d.Std() > ceiling {
		return ceiling
	}
	return d.Std()
}

// IsRiskPath reports whether a repo-relative path matches a risk path,
// including the ones every repo has.
//
// It fails closed: on a Loop that did not come from ParseLoop the patterns
// are compiled here, and a pattern that does not compile makes every path
// a risk path.
func (l *Loop) IsRiskPath(path string) bool {
	path = strings.TrimPrefix(path, "/")
	res := l.risk
	if res == nil {
		for _, g := range append(append([]string(nil), alwaysRisk...), l.RiskPaths...) {
			re, err := compileGlob(g)
			if err != nil {
				return true
			}
			res = append(res, re)
		}
	}
	for _, re := range res {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

// RiskPathsHit returns the changed paths that are risk paths, in order.
func (l *Loop) RiskPathsHit(paths []string) []string {
	var hit []string
	for _, p := range paths {
		if l.IsRiskPath(p) {
			hit = append(hit, p)
		}
	}
	return hit
}

func (l *Loop) validateDeploy(p *problems) {
	if u, err := url.Parse(l.Deploy.DevURL); err != nil || u.Scheme != "https" || u.Host == "" {
		p.add("deploy.dev_url: want an https URL, got %q", l.Deploy.DevURL)
	}
	if l.Deploy.DevWorkflow == "" {
		p.add("deploy.dev_workflow: required")
	}
	if l.Deploy.ProdWorkflow == "" {
		p.add("deploy.prod_workflow: required")
	}
}

func (l *Loop) validateValidate(p *problems) {
	if strings.TrimSpace(l.Validate.E2ECommand) == "" {
		p.add("validate.e2e_command: required")
	} else if !e2eRe.MatchString(l.Validate.E2ECommand) {
		// The validator may run only Bash(npx playwright:*) and
		// Bash(node:*); chuck-worker sets BASE_URL to the dev URL.
		p.add("validate.e2e_command: must start with \"npx playwright\" or \"node\" (BASE_URL is already the dev URL)")
	}
	if strings.Contains(l.Validate.Setup, "--with-deps") {
		// Setup runs as the image's non-root user, which cannot install
		// system packages; the image already has Chromium's.
		p.add("validate.setup: drop --with-deps; setup runs without root and the image has Chromium's system libraries")
	}
	for i, s := range l.Validate.Smoke {
		if strings.TrimSpace(s) == "" {
			p.add("validate.smoke[%d]: empty", i)
		}
	}
}
