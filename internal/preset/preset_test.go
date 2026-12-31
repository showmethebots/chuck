package preset

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

func files(t *testing.T, o Options) map[string]string {
	t.Helper()
	fs, err := Files(o)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range fs {
		out[f.Path] = string(f.Data)
	}
	return out
}

func opts(s Stack) Options {
	return Options{Stack: s, DefaultBranch: "main", CodeOwner: "clark"}
}

// fake answers GETs from canned bodies; anything else is a 404.
type fake map[string]string

func (f fake) Get(_ context.Context, path string) ([]byte, error) {
	if b, ok := f[path]; ok {
		return []byte(b), nil
	}
	return nil, &doctor.StatusError{Status: 404, Path: path}
}

// repo is GitHub as doctor reads it: the preset's files on main, behind the
// gate's rulesets.
func repo(gate doctor.Gate, fs map[string]string) fake {
	approvals, lastPush, loop := 0, false, `,{"context":"chuck/loop","integration_id":77}`
	if gate == doctor.GateOwner {
		approvals, lastPush, loop = 1, true, ""
	}
	f := fake{
		"/repos/o/r": `{"default_branch":"main"}`,
		"/repos/o/r/rulesets?includes_parents=true&per_page=100": `[{"id":1},{"id":2},{"id":3}]`,
		"/repos/o/r/rulesets/1?includes_parents=true": fmt.Sprintf(`{"id":1,"name":"main","target":"branch","enforcement":"active",
			"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]}},
			"rules":[{"type":"deletion"},{"type":"non_fast_forward"},
			{"type":"pull_request","parameters":{"required_approving_review_count":%d,"dismiss_stale_reviews_on_push":true,"require_code_owner_review":true,"require_last_push_approval":%t}},
			{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"ci","integration_id":15368}%s]}}],
			"bypass_actors":[]}`, approvals, lastPush, loop),
		"/repos/o/r/rulesets/2?includes_parents=true": `{"id":2,"name":"locks","target":"branch","enforcement":"active",
			"conditions":{"ref_name":{"include":["~ALL"],"exclude":["~DEFAULT_BRANCH","refs/heads/builders/usher/**"]}},
			"rules":[{"type":"creation"},{"type":"update"}],"bypass_actors":[]}`,
		"/repos/o/r/rulesets/3?includes_parents=true": `{"id":3,"name":"tags","target":"tag","enforcement":"active",
			"conditions":{"ref_name":{"include":["~ALL"],"exclude":[]}},
			"rules":[{"type":"creation"},{"type":"update"},{"type":"deletion"}],"bypass_actors":[]}`,
		"/repos/o/r/codeowners/errors?ref=main":          `{"errors":[]}`,
		"/repos/o/r/actions/secrets":                     `{"total_count":0}`,
		"/repos/o/r/actions/organization-secrets":        `{"total_count":0}`,
		"/repos/o/r/environments?per_page=100":           `{"environments":[]}`,
		"/repos/o/r/actions/permissions/workflow":        `{"default_workflow_permissions":"read"}`,
		"/repos/o/r/contents/.github/workflows?ref=main": `[{"path":".github/workflows/ci.yml","type":"file"}]`,
		"/user/9":            `{"id":9,"login":"smtb-builder[bot]"}`,
		"/apps/smtb-builder": `{"id":5,"slug":"smtb-builder","permissions":{"contents":"write","statuses":"read"}}`,
	}
	for path, content := range fs {
		b, _ := json.Marshal(map[string]string{
			"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)),
		})
		f["/repos/o/r/contents/"+path+"?ref=main"] = string(b)
	}
	return f
}

func TestDoctorPassesOnEveryPreset(t *testing.T) {
	chuck := &config.Chuck{Builders: []config.Builder{
		{Name: "usher", AppID: 5, BotID: 9, BranchPrefix: "builders/usher/"},
	}}
	for _, s := range All {
		for _, gate := range []doctor.Gate{doctor.GateChuck, doctor.GateOwner} {
			for _, builder := range []string{"", "usher"} {
				t.Run(fmt.Sprintf("%s/%s/%s", s, gate, builder), func(t *testing.T) {
					o := opts(s)
					o.Gate, o.Builder = gate, builder
					o.Risk = []string{"infra/**", "docs/*"}
					f := repo(gate, files(t, o))
					if builder == "" {
						// No builder, so no lane is left open.
						k := "/repos/o/r/rulesets/2?includes_parents=true"
						f[k] = strings.Replace(f[k], `,"refs/heads/builders/usher/**"`, "", 1)
					}
					rep := doctor.Run(context.Background(), f, doctor.Options{
						Owner: "o", Repo: "r", CodeOwner: "clark", Gate: gate, ChuckAppID: 77, Chuck: chuck,
					})
					for _, r := range rep.Rows {
						if r.Status != doctor.Pass {
							t.Errorf("%s: %s %s", r.Check, r.Status, r.Detail)
						}
					}
				})
			}
		}
	}
}

func TestLoopJSON(t *testing.T) {
	for _, s := range All {
		o := opts(s)
		o.Builder = "usher"
		o.Labels = map[string]int64{"builder:usher": 1, "priority:p0": 2}
		l, err := config.ParseLoop([]byte(files(t, o)[config.LoopFile]))
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if !l.MergeOnly() || !l.AutoMerge || l.AutoAdvance || l.WIPLimit != 1 || l.Limits.StaleHours != 12 || l.Limits.ReviewRounds != 3 {
			t.Errorf("%s: defaults: %+v", s, l)
		}
		if l.ModelFor(config.StageIntake) != DefaultIntakeModel || l.ModelFor(config.StageReview) != DefaultModel {
			t.Errorf("%s: models %v", s, l.Models)
		}
		if !slices.Equal(l.Builders, []string{"usher"}) || l.Labels["priority:p0"] != 2 {
			t.Errorf("%s: builders %v labels %v", s, l.Builders, l.Labels)
		}
	}
	o := opts(Go)
	o.Gate = doctor.GateOwner
	l, err := config.ParseLoop([]byte(files(t, o)[config.LoopFile]))
	if err != nil {
		t.Fatal(err)
	}
	if l.AutoMerge || len(l.Builders) != 0 {
		t.Errorf("owner gate: auto_merge %t builders %v", l.AutoMerge, l.Builders)
	}
}

// chuck never merges a change to a file its own setup wrote by itself.
func TestEveryFileOfASetupIsARiskPath(t *testing.T) {
	_, skills, err := Skills()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range All {
		o := opts(s)
		wrote, err := Files(o)
		if err != nil {
			t.Fatal(err)
		}
		agent, err := AgentFiles(o)
		if err != nil {
			t.Fatal(err)
		}
		l, err := config.ParseLoop([]byte(files(t, o)[config.LoopFile]))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range slices.Concat(wrote, agent, skills) {
			if !l.IsRiskPath(f.Path) {
				t.Errorf("%s: %s is not a risk path", s, f.Path)
			}
		}
		for _, p := range []string{"sub/AGENTS.md", "sub/CLAUDE.md", "CLAUDE.local.md", "sub/.claude/settings.json", "sub/.claude", ".mcp.json"} {
			if !l.IsRiskPath(p) {
				t.Errorf("%s: %s is not a risk path", s, p)
			}
		}
	}
}

func TestWorker(t *testing.T) {
	fs := files(t, opts(Worker))
	l, err := config.ParseLoop([]byte(fs[config.LoopFile]))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		".npmrc", ".dev.vars", "apps/web/.env", ".husky/pre-commit", "migrations/0001_init.sql", "db/seed.sql",
		"src/auth.ts", "src/lib/requireAuth.ts", "src/AUTH/x.ts", "src/access/policy.ts", "src/AccessPolicy.ts",
		"src/identity.ts", "test/jwt.test.ts", "src/JWT.ts",
		"package.json", "apps/web/package-lock.json", "npm-shrinkwrap.json", "node_modules/x/index.js", "binding.gyp",
		"tsconfig.build.json", "jsconfig.json", "vite.config.ts", "playwright.config.ts", "wrangler.jsonc", "box/Dockerfile",
	} {
		if !l.IsRiskPath(p) {
			t.Errorf("%s is not a risk path", p)
		}
	}
	for _, p := range []string{"src/index.ts", "public/style.css", "README.md", "test/board.test.ts"} {
		if l.IsRiskPath(p) {
			t.Errorf("%s is a risk path", p)
		}
	}

	var w struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Steps []struct {
				Uses string `yaml:"uses"`
				If   string `yaml:"if"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(fs[CIFile]), &w); err != nil {
		t.Fatal(err)
	}
	steps := w.Jobs[CIJob].Steps
	if len(w.Jobs) != 1 || len(w.Permissions) != 1 || w.Permissions["contents"] != "read" || len(steps) != 5 {
		t.Fatalf("workflow:\n%s", fs[CIFile])
	}
	if steps[2].Run != "npm ci" || steps[3].Run != "npx playwright install --with-deps chromium" || steps[4].Run != "npm run ci" {
		t.Errorf("steps %+v", steps)
	}
	// Only the browser waits on a file: a skipped test step would pass.
	if steps[3].If != "hashFiles('playwright.config.*') != ''" || steps[2].If+steps[4].If != "" {
		t.Errorf("steps %+v", steps)
	}
}

func TestCodeowners(t *testing.T) {
	o := opts(Static)
	o.CodeOwner = "@clark"
	o.Risk = []string{"Makefile", ".github/**", "infra/**"}
	want := `/.claude/** @clark
/.github/** @clark
/**/AGENTS.md @clark
/**/CLAUDE.md @clark
/**/CLAUDE.local.md @clark
/**/.claude @clark
/**/.claude/** @clark
/**/.mcp.json @clark
/GNUmakefile @clark
/makefile @clark
/Makefile @clark
/**/*.mk @clark
/**/Dockerfile @clark
/infra/** @clark
`
	if got := files(t, o)[CodeownersFile]; got != want {
		t.Errorf("chuck gate:\n%s", got)
	}
	o.Gate = doctor.GateOwner
	if got := files(t, o)[CodeownersFile]; got != "* @clark\n" {
		t.Errorf("owner gate: %q", got)
	}
}

// The test command and branch are data in the workflow, never its shape.
func TestWorkflowQuotesTheCommand(t *testing.T) {
	o := opts(Node)
	o.Test = `npm test && echo "a: b" # <x>`
	o.DefaultBranch = "release/1.x"
	var w struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(files(t, o)[CIFile]), &w); err != nil {
		t.Fatal(err)
	}
	steps := w.Jobs[CIJob].Steps
	if len(w.Jobs) != 1 || len(steps) != 4 || steps[3].Run != o.Test {
		t.Fatalf("jobs %+v", w.Jobs)
	}
	push, _ := w.On["push"].(map[string]any)
	if fmt.Sprint(push["branches"]) != "[release/1.x]" {
		t.Errorf("branches %v", push)
	}
}

func TestRefused(t *testing.T) {
	for name, change := range map[string]func(*Options){
		"stack":            func(o *Options) { o.Stack = "cobol" },
		"gate":             func(o *Options) { o.Gate = "none" },
		"no owner":         func(o *Options) { o.CodeOwner = "" },
		"owner with space": func(o *Options) { o.CodeOwner = "a b" },
		"branch":           func(o *Options) { o.DefaultBranch = "a]" },
		"two-line test":    func(o *Options) { o.Test = "a\nb" },
		"blank test":       func(o *Options) { o.Test = "  " },
		"expression":       func(o *Options) { o.Test = "echo ${{ github.token }}" },
		"risk with space":  func(o *Options) { o.Risk = []string{"a b"} },
		"risk with #":      func(o *Options) { o.Risk = []string{"a#"} },
		"risk glob":        func(o *Options) { o.Risk = []string{"/a"} },
		"builder name":     func(o *Options) { o.Builder = "Usher" },
		"wip":              func(o *Options) { o.WIP = -1 },
		"model":            func(o *Options) { o.Model = "gpt" },
		"other label":      func(o *Options) { o.Labels = map[string]int64{"builder:usher": 1} },
	} {
		o := opts(Go)
		change(&o)
		if _, err := Files(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGuess(t *testing.T) {
	for want, root := range map[Stack][]string{
		Go:     {"go.mod", "package.json", "wrangler.toml"},
		Worker: {"package.json", "wrangler.jsonc"},
		Node:   {"README.md", "package.json"},
		Static: {"index.html"},
	} {
		if got := Guess(root); got != want {
			t.Errorf("Guess(%v) = %s, want %s", root, got, want)
		}
	}
	// No package.json, so npm ci would fail.
	if got := Guess([]string{"wrangler.toml", "index.html"}); got != Static {
		t.Errorf("wrangler alone: %s", got)
	}
}

func TestChoicesNamesEveryStack(t *testing.T) {
	var names []string
	for _, s := range All {
		names = append(names, string(s))
	}
	last := len(names) - 1
	if want := strings.Join(names[:last], ", ") + " or " + names[last]; Choices != want || len(All) != len(stacks) {
		t.Errorf("Choices %q, want %q; %d stacks", Choices, want, len(stacks))
	}
}
