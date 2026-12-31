// Package preset holds what `chuck repo add` (#115) and `chuck repo new`
// (#97) write for a stack: the CI workflow, the risk paths, and the
// loop.json and CODEOWNERS built from them. Presets live here so each is
// reviewed once; a change to one goes through chuck's own review.
//
// The package does no I/O: it turns options into file contents.
package preset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

// Stack names a preset.
type Stack string

// The stacks with a preset.
const (
	Worker Stack = "worker"
	Node   Stack = "node"
	Go     Stack = "go"
	Static Stack = "static"
)

// All is every stack with a preset, in the order a person picks from, and
// Choices is how a message lists them.
var All = []Stack{Worker, Node, Go, Static}

const Choices = "worker, node, go or static"

// The files a preset writes.
const (
	CIFile         = ".github/workflows/ci.yml"
	CodeownersFile = ".github/CODEOWNERS"
)

// CIJob is the one job every preset's workflow has, and so the check a
// gated repo requires.
const CIJob = "ci"

// Defaults for the options a repo may leave unset.
const (
	DefaultIntakeModel = "claude-opus-5-6"
	DefaultModel       = "claude-sonnet-5-6"
	DefaultWIP         = 1
	DefaultStaleHours  = 12
	DefaultRounds      = 3
)

const (
	maxTurns    = 60
	machine     = "shared-cpu-2x:2048"
	mergeMethod = "SQUASH"
)

// Every action is pinned to a commit SHA with its version beside it. To
// bump one, re-resolve the SHA for the new release; don't edit the comment
// alone.
// An action chuck's own workflows also use must carry the same pin there
// (TestPinsMatchCI), so bump both copies together.
const (
	checkout  = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1"
	setupGo   = "actions/setup-go@b7ad1dad31e06c5925ef5d2fc7ad053ef454303e # v7.0.0"
	setupNode = "actions/setup-node@8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce # v7.2.0"
)

type stack struct {
	// test is the default CI test command.
	test string
	// setup is the workflow steps between the checkout and the test.
	setup string
	// risk is what chuck never merges by itself, besides agentRisk. It
	// covers, at least, what defines the default test command and what names
	// the dependencies.
	risk []string
}

// agentRisk is the rules and tools agents read, at any depth, which are
// risk paths whatever the stack: without them a builder's change to its own
// rules could merge on a clean review alone. A .claude that is a link is
// itself the file.
var agentRisk = []string{"**/" + AgentsFile, "**/" + ClaudeFile, "**/CLAUDE.local.md", "**/.claude", "**/.claude/**", "**/.mcp.json"}

// inAnyName matches every file and directory with one of the words in its
// name, in the cases code spells it. Globs are case sensitive.
func inAnyName(words ...string) []string {
	var globs []string
	for _, w := range words {
		for _, s := range []string{w, strings.ToUpper(w[:1]) + w[1:], strings.ToUpper(w)} {
			globs = append(globs, "**/*"+s+"*", "**/*"+s+"*/**")
		}
	}
	return globs
}

var stacks = map[Stack]stack{
	// A Cloudflare Worker with npm, D1 migrations and Playwright. Its
	// sign-in checks are its own code, so files named with one of four words
	// for them are risk paths. So are dot files and the configs of wrangler,
	// TypeScript and tools that name theirs *.config.*: they can change what
	// npm run ci runs. Anything else is for the repo to add.
	Worker: {
		test: "npm run ci",
		setup: "      - uses: " + setupNode + "\n" +
			"        with:\n" +
			"          node-version: 24\n" +
			"          package-manager-cache: false\n" +
			"      - run: npm ci\n" +
			// Without a Playwright config there may be no Playwright in the
			// lockfile, and npx would fetch whatever is newest.
			"      - if: hashFiles('playwright.config.*') != ''\n" +
			"        run: npx playwright install --with-deps chromium\n",
		risk: slices.Concat(
			[]string{"**/.*", "**/.*/**", "**/migrations/**", "**/*.sql"},
			inAnyName("auth", "access", "identity", "jwt"),
			[]string{
				"**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json",
				"**/node_modules", "**/node_modules/**", "**/binding.gyp",
				"**/tsconfig*.json", "**/jsconfig*.json", "**/*.config.*", "**/wrangler.*",
				"**/Dockerfile", // a Worker can run a container
			},
		),
	},
	Node: {
		test: "npm run ci",
		setup: "      - uses: " + setupNode + "\n" +
			"        with:\n" +
			"          node-version: 24\n" +
			"      - run: npm ci\n",
		risk: []string{"**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json", "**/.npmrc", "**/Dockerfile", "**/migrations/**"},
	},
	Go: {
		test: "go test ./...",
		setup: "      - uses: " + setupGo + "\n" +
			"        with:\n" +
			"          go-version-file: go.mod\n",
		risk: []string{"**/go.mod", "**/go.sum", "go.work", "go.work.sum", "vendor/**", "**/Dockerfile", "**/migrations/**"},
	},
	Static: {
		test: "make test",
		// make reads GNUmakefile and makefile before Makefile.
		risk: []string{"GNUmakefile", "makefile", "Makefile", "**/*.mk", "**/Dockerfile"},
	},
}

// Guess picks a stack from the names of the files at a repo's root.
func Guess(rootFiles []string) Stack {
	switch {
	case slices.Contains(rootFiles, "go.mod"):
		return Go
	case slices.Contains(rootFiles, "package.json") && slices.ContainsFunc(rootFiles, isWrangler):
		return Worker
	case slices.Contains(rootFiles, "package.json"):
		return Node
	}
	return Static
}

// isWrangler is whether a file is where wrangler reads a Worker's settings.
func isWrangler(name string) bool {
	return name == "wrangler.jsonc" || name == "wrangler.json" || name == "wrangler.toml"
}

// TestCommand is the stack's default CI test command, "" for a stack with
// no preset.
func TestCommand(s Stack) string { return stacks[s].test }

// CheckTest says why cmd cannot be a CI test command.
func CheckTest(cmd string) error {
	if strings.TrimSpace(cmd) == "" || strings.ContainsFunc(cmd, unicode.IsControl) || strings.Contains(cmd, "${{") {
		return fmt.Errorf("test command %q: want one line, with no ${{ }} expression", cmd)
	}
	return nil
}

// CheckRisk says why glob cannot be an added risk path.
func CheckRisk(glob string) error {
	// CODEOWNERS splits a line on spaces and starts a comment at #.
	if strings.ContainsFunc(glob, unicode.IsSpace) || strings.Contains(glob, "#") {
		return fmt.Errorf("risk path %q: CODEOWNERS cannot hold a space or #", glob)
	}
	return config.CheckGlob(glob)
}

// Options is what differs between repos. An empty field takes its default.
type Options struct {
	Stack         Stack
	DefaultBranch string
	// CodeOwner is the GitHub user or org/team CODEOWNERS names.
	CodeOwner string
	// Gate is who merges: doctor.GateChuck (the default) lets chuck merge
	// what nothing holds; doctor.GateOwner keeps every merge the owner's.
	Gate doctor.Gate
	// Test is the CI test command; empty takes the stack's.
	Test string
	// Risk is risk paths added to the stack's.
	Risk []string
	// Builder is the one builder the repo names, if any.
	Builder     string
	IntakeModel string
	Model       string
	WIP         int
	StaleHours  int
	Rounds      int
	// Labels pins label names to ids (loop.json's "labels").
	Labels map[string]int64
	// Repo ("owner/name") and Visibility, when known, go into the project
	// profile (AgentFiles).
	Repo, Visibility string
	// OwnCI says the repo keeps CI of its own, so chuck's workflow, and the
	// test command in it, is not what runs there.
	OwnCI bool
	// OtherOwners says the repo's CODEOWNERS names somebody besides
	// CodeOwner, whose review is then enough for what the rule covers.
	OtherOwners bool
}

// File is one file a preset writes.
type File struct {
	Path string
	Data []byte
}

var (
	ownerRe  = regexp.MustCompile(`^[A-Za-z0-9-]+(/[A-Za-z0-9_.-]+)?$`)
	branchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// Files returns the CI workflow, loop.json and CODEOWNERS for o, in that
// order. The loop.json always passes chuck validate, or Files fails.
func Files(o Options) ([]File, error) {
	s, ok := stacks[o.Stack]
	if !ok {
		return nil, fmt.Errorf("stack %q: want "+Choices, o.Stack)
	}
	if o.Gate == doctor.GateAuto {
		o.Gate = doctor.GateChuck
	}
	if o.Gate != doctor.GateChuck && o.Gate != doctor.GateOwner {
		return nil, fmt.Errorf("gate %q: want %s or %s", o.Gate, doctor.GateChuck, doctor.GateOwner)
	}
	owner := strings.TrimPrefix(o.CodeOwner, "@")
	if !ownerRe.MatchString(owner) {
		return nil, fmt.Errorf("code owner %q: want a GitHub login or org/team", o.CodeOwner)
	}
	// Checked here as well as by ParseLoop: it goes into the workflow too.
	if !branchRe.MatchString(o.DefaultBranch) {
		return nil, fmt.Errorf("default branch %q: want a branch name", o.DefaultBranch)
	}
	if o.Test == "" {
		o.Test = s.test
	}
	if err := CheckTest(o.Test); err != nil {
		return nil, err
	}

	risk := slices.Concat(agentRisk, s.risk)
	for _, g := range o.Risk {
		if err := CheckRisk(g); err != nil {
			return nil, err
		}
		if !slices.Contains(risk, g) {
			risk = append(risk, g)
		}
	}

	loop, err := loopJSON(o, risk)
	if err != nil {
		return nil, err
	}
	ci, err := workflow(s, o)
	if err != nil {
		return nil, err
	}
	return []File{
		{CIFile, ci},
		{config.LoopFile, loop},
		{CodeownersFile, codeowners(o.Gate, owner, risk)},
	}, nil
}

// marshal is JSON that keeps <, > and & as they are.
func marshal(v any, indent string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func workflow(s stack, o Options) ([]byte, error) {
	// A JSON string is a YAML double-quoted scalar, so the command cannot
	// change the workflow's shape.
	test, err := marshal(o.Test, "")
	if err != nil {
		return nil, err
	}
	branch, err := marshal(o.DefaultBranch, "")
	if err != nil {
		return nil, err
	}
	return []byte("name: ci\n\n" +
		"on:\n" +
		"  pull_request:\n" +
		"  push:\n" +
		"    branches: [" + strings.TrimSpace(string(branch)) + "]\n\n" +
		"permissions:\n" +
		"  contents: read\n\n" +
		"jobs:\n" +
		"  " + CIJob + ":\n" +
		"    runs-on: ubuntu-latest\n" +
		"    steps:\n" +
		"      - uses: " + checkout + "\n" +
		"        with:\n" +
		"          persist-credentials: false\n" +
		s.setup +
		"      - run: " + string(test)), nil
}

// pinRe is an action at a pinned commit, as chuck writes one.
var pinRe = regexp.MustCompile(`(uses: [^@\s]+@)[0-9a-f]{40} # v([0-9.]+)`)

// KeepPins gives a workflow Files writes the pins old has for the same
// actions where old's version is the newer one, so a setup never undoes a
// bump made in the repo.
func KeepPins(old, data []byte) []byte {
	pins := map[string][][]byte{}
	for _, m := range pinRe.FindAllSubmatch(old, -1) {
		pins[string(m[1])] = m
	}
	return pinRe.ReplaceAllFunc(data, func(use []byte) []byte {
		m := pinRe.FindSubmatch(use)
		if pin := pins[string(m[1])]; pin != nil && slices.Compare(version(pin[2]), version(m[2])) > 0 {
			return pin[0]
		}
		return use
	})
}

// version is the numbers of a version such as 7.0.1.
func version(v []byte) []int {
	var out []int
	for part := range strings.SplitSeq(string(v), ".") {
		n, _ := strconv.Atoi(part)
		out = append(out, n)
	}
	return out
}

// WroteCI reports whether data is a workflow Files writes, for whatever
// stack, test command, branch and version of the actions. Any other one is
// the repo's own.
func WroteCI(data []byte) bool {
	s := string(data)
	var o Options
	_, test, _ := strings.Cut(s[max(strings.LastIndex(s, "\n      - run: "), 0):], "- run: ")
	_, branch, _ := strings.Cut(s, "\n    branches: [")
	branch, _, _ = strings.Cut(branch, "]\n")
	if json.Unmarshal([]byte(test), &o.Test) != nil || json.Unmarshal([]byte(branch), &o.DefaultBranch) != nil {
		return false
	}
	unpinned := func(b []byte) []byte { return pinRe.ReplaceAll(b, []byte("$1")) }
	for _, st := range stacks {
		if b, err := workflow(st, o); err == nil && bytes.Equal(unpinned(b), unpinned(data)) {
			return true
		}
	}
	return false
}

// loopJSON writes a merge-only loop.json (#89): neither deploy nor
// validate.
func loopJSON(o Options, risk []string) ([]byte, error) {
	type limits struct {
		ReviewRounds int `json:"review_rounds"`
		StaleHours   int `json:"stale_hours"`
	}
	v := struct {
		DefaultBranch string            `json:"default_branch"`
		WIPLimit      int               `json:"wip_limit"`
		MergeMethod   string            `json:"merge_method"`
		AutoAdvance   bool              `json:"auto_advance"`
		AutoMerge     bool              `json:"auto_merge"`
		Builders      []string          `json:"builders,omitempty"`
		Labels        map[string]int64  `json:"labels,omitempty"`
		Limits        limits            `json:"limits"`
		Models        map[string]string `json:"models"`
		MaxTurns      map[string]int    `json:"max_turns"`
		Machines      map[string]string `json:"machines"`
		RiskPaths     []string          `json:"risk_paths"`
	}{
		DefaultBranch: o.DefaultBranch,
		WIPLimit:      orInt(o.WIP, DefaultWIP),
		MergeMethod:   mergeMethod,
		AutoMerge:     o.Gate == doctor.GateChuck,
		Labels:        o.Labels,
		Limits:        limits{orInt(o.Rounds, DefaultRounds), orInt(o.StaleHours, DefaultStaleHours)},
		Models: map[string]string{
			"default": orString(o.Model, DefaultModel),
			"intake":  orString(o.IntakeModel, DefaultIntakeModel),
		},
		MaxTurns:  map[string]int{"default": maxTurns},
		Machines:  map[string]string{"default": machine},
		RiskPaths: risk,
	}
	if o.Builder != "" {
		v.Builders = []string{o.Builder}
	}
	for name := range o.Labels {
		if b, ok := strings.CutPrefix(name, "builder:"); ok && b != o.Builder {
			return nil, errors.New("labels: " + name + " is not the repo's builder")
		}
	}
	b, err := marshal(v, "  ")
	if err != nil {
		return nil, err
	}
	if _, err := config.ParseLoop(b); err != nil {
		return nil, err
	}
	return b, nil
}

// codeowners gives the owner everything under an owner gate, and under a
// chuck gate only what chuck never merges by itself. Each pattern starts
// with "/": CODEOWNERS would otherwise match "go.work" in any directory,
// and risk paths are root-anchored.
func codeowners(gate doctor.Gate, owner string, risk []string) []byte {
	patterns := []string{"*"}
	if gate == doctor.GateChuck {
		patterns = []string{"/.claude/**", "/.github/**"}
		for _, g := range risk {
			if p := "/" + g; !slices.Contains(patterns, p) {
				patterns = append(patterns, p)
			}
		}
	}
	var b strings.Builder
	for _, p := range patterns {
		b.WriteString(p + " @" + owner + "\n")
	}
	return []byte(b.String())
}

func orInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func orString(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
