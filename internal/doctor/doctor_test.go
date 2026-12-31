package doctor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

// fake answers GETs from canned bodies; anything else is a 404.
type fake map[string]string

func (f fake) Get(_ context.Context, path string) ([]byte, error) {
	if b, ok := f[path]; ok {
		return []byte(b), nil
	}
	return nil, &StatusError{Status: 404, Path: path}
}

func (f fake) file(path, content string) {
	b, _ := json.Marshal(map[string]string{
		"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content)),
	})
	f["/repos/o/r/contents/"+path+"?ref=main"] = string(b)
}

const loopJSON = `{
  "default_branch": "main", "wip_limit": 1, "merge_method": "SQUASH", "auto_merge": true,
  "limits": { "review_rounds": 3, "stale_hours": 48 },
  "models": { "default": "claude-sonnet-5-5" }, "max_turns": { "default": 10 },
  "machines": { "default": "shared-cpu-1x:1024" },
  "risk_paths": ["go.mod"], "builders": ["tinker"]
}`

const ciYML = `
name: ci
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: make test
`

const gateRuleset = `{"id":1,"name":"main","target":"branch","enforcement":"active",
 "conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]}},
 "rules":[{"type":"deletion"},{"type":"non_fast_forward"},
  {"type":"pull_request","parameters":{"required_approving_review_count":0,"dismiss_stale_reviews_on_push":true,"require_code_owner_review":true,"require_last_push_approval":false}},
  {"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"test","integration_id":15368},{"context":"chuck/loop","integration_id":77}]}}],
 "bypass_actors":[]}`

const lockRuleset = `{"id":2,"name":"locks","target":"branch","enforcement":"active",
 "conditions":{"ref_name":{"include":["~ALL"],"exclude":["~DEFAULT_BRANCH","refs/heads/builders/tinker/**"]}},
 "rules":[{"type":"creation"},{"type":"update"}],"bypass_actors":[]}`

const tagRuleset = `{"id":3,"name":"tags","target":"tag","enforcement":"active",
 "conditions":{"ref_name":{"include":["~ALL"],"exclude":[]}},
 "rules":[{"type":"creation"},{"type":"update"},{"type":"deletion"}],"bypass_actors":[]}`

// approvals makes a ruleset require what the owner-reviewed gate does.
func approvals(ruleset string) string {
	return strings.NewReplacer(`"required_approving_review_count":0`, `"required_approving_review_count":1`,
		`"require_last_push_approval":false`, `"require_last_push_approval":true`).Replace(ruleset)
}

func testChuck(t *testing.T) *config.Chuck {
	t.Helper()
	return &config.Chuck{Builders: []config.Builder{
		{Name: "tinker", AppID: 5, BotID: 9, BranchPrefix: "builders/tinker/"},
	}}
}

// good is a repo every check passes on, under the chuck-gated gate.
func good() fake {
	f := fake{
		"/repos/o/r": `{"default_branch":"main"}`,
		"/repos/o/r/rulesets?includes_parents=true&per_page=100":  `[{"id":1},{"id":2},{"id":3}]`,
		"/repos/o/r/rulesets/1?includes_parents=true":             gateRuleset,
		"/repos/o/r/rulesets/2?includes_parents=true":             lockRuleset,
		"/repos/o/r/rulesets/3?includes_parents=true":             tagRuleset,
		"/repos/o/r/codeowners/errors?ref=main":                   `{"errors":[]}`,
		"/repos/o/r/actions/secrets":                              `{"total_count":0}`,
		"/repos/o/r/actions/organization-secrets":                 `{"total_count":0}`,
		"/repos/o/r/environments?per_page=100":                    `{"environments":[{"name":"prod"}]}`,
		"/repos/o/r/environments/prod/secrets":                    `{"total_count":1}`,
		"/repos/o/r/environments/prod/deployment-branch-policies": `{"branch_policies":[{"name":"main","type":"branch"}]}`,
		"/repos/o/r/actions/permissions/workflow":                 `{"default_workflow_permissions":"read"}`,
		"/repos/o/r/contents/.github/workflows?ref=main":          `[{"path":".github/workflows/ci.yml","type":"file"}]`,
		"/user/9":            `{"id":9,"login":"smtb-builder[bot]"}`,
		"/apps/smtb-builder": `{"id":5,"slug":"smtb-builder","permissions":{"contents":"write","statuses":"read"}}`,
	}
	f.file(".claude/loop.json", loopJSON)
	f.file(".github/CODEOWNERS", "* @clark\n.claude/** @clark\n.github/** @clark\ngo.mod @clark\n")
	f.file(".github/workflows/ci.yml", ciYML)
	return f
}

func opts(t *testing.T) Options {
	return Options{Owner: "o", Repo: "r", CodeOwner: "clark", ChuckAppID: 77, Chuck: testChuck(t)}
}

func status(rep *Report, check string) string {
	for _, r := range rep.Rows {
		if r.Check == check {
			return r.Status
		}
	}
	return "absent"
}

func TestGoodRepoPasses(t *testing.T) {
	rep := Run(context.Background(), good(), opts(t))
	for _, r := range rep.Rows {
		if r.Status != Pass {
			t.Errorf("%s: %s %s", r.Check, r.Status, r.Detail)
		}
	}
	if !rep.Ready() || rep.Misses() != 0 {
		t.Fatalf("not ready: %+v", rep)
	}
	if len(rep.Rows) < 15 {
		t.Fatalf("only %d rows", len(rep.Rows))
	}
}

func TestOwnerReviewedGate(t *testing.T) {
	f := good()
	f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.ReplaceAll(gateRuleset,
		`,{"context":"chuck/loop","integration_id":77}`, "")
	f["/repos/o/r/rulesets/1?includes_parents=true"] = approvals(f["/repos/o/r/rulesets/1?includes_parents=true"])
	o := opts(t)
	rep := Run(context.Background(), f, o)
	if status(rep, "default branch: gate owner-reviewed") != Pass || rep.Misses() != 0 {
		t.Fatalf("auto gate on a repo without chuck/loop: %+v", rep.Rows)
	}
	o.Gate = GateChuck
	rep = Run(context.Background(), f, o)
	if status(rep, "default branch: gate chuck-gated") != Miss {
		t.Fatalf("chuck-gated asked for, chuck/loop not required: %+v", rep.Rows)
	}
}

func TestMisses(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(f fake, o *Options)
		check string
		want  string
	}{
		{"no pull request rule", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, `{"type":"pull_request"`, `{"type":"x"`, 1)
		}, "default branch: pull request required", Miss},
		{"stale approvals kept", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, `"dismiss_stale_reviews_on_push":true`, `"dismiss_stale_reviews_on_push":false`, 1)
		}, "default branch: stale approvals dismissed", Miss},
		{"force push allowed", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, `{"type":"non_fast_forward"},`, "", 1)
		}, "default branch: no force push", Miss},
		{"ruleset disabled", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, `"active"`, `"disabled"`, 1)
		}, "default branch: pull request required", Miss},
		{"chuck/loop from another App", func(f fake, o *Options) { o.ChuckAppID = 78 }, "default branch: gate chuck-gated", Miss},
		{"chuck app id unknown", func(f fake, o *Options) { o.ChuckAppID = 0 }, "default branch: gate chuck-gated", Miss},
		{"ci job not required", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", ciYML+"  lint:\n    runs-on: ubuntu-latest\n    steps:\n      - run: make lint\n")
		}, "required checks", Miss},
		{"ci job required from another source", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, `"test","integration_id":15368`, `"test","integration_id":1`, 1)
		}, "required checks", Miss},
		{"conditional job is a review", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", ciYML+"  deploy:\n    if: github.ref == 'refs/heads/main'\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n")
		}, "required checks", Review},
		{"matrix job is a review", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", ciYML+"  m:\n    strategy:\n      matrix:\n        v: [1, 2]\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n")
		}, "required checks", Review},
		{"branches not locked", func(f fake, _ *Options) {
			delete(f, "/repos/o/r/rulesets/2?includes_parents=true")
			f["/repos/o/r/rulesets?includes_parents=true&per_page=100"] = `[{"id":1},{"id":3}]`
		}, "branch locks", Miss},
		{"lane locked", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/2?includes_parents=true"] = strings.Replace(lockRuleset, `,"refs/heads/builders/tinker/**"`, "", 1)
		}, "branch locks", Miss},
		{"tags not locked", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/3?includes_parents=true"] = strings.Replace(tagRuleset, `{"type":"deletion"}`, `{"type":"x"}`, 1)
		}, "tag lock", Miss},
		{"builder can bypass", func(f fake, _ *Options) {
			f["/repos/o/r/rulesets/2?includes_parents=true"] = strings.Replace(lockRuleset, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"Integration"}]`, 1)
		}, "builder bypass", Miss},
		{"codeowners errors", func(f fake, _ *Options) {
			f["/repos/o/r/codeowners/errors?ref=main"] = `{"errors":[{"line":2,"kind":"Unknown owner"}]}`
		}, "CODEOWNERS errors", Miss},
		{"codeowners rule names someone else", func(f fake, _ *Options) {
			f.file(".github/CODEOWNERS", "* @clark\n.github/** @clark @mallory\nweb/ @mallory\n")
		}, "CODEOWNERS owner", Miss},
		{"codeowners does not cover risk path", func(f fake, _ *Options) {
			f.file(".github/CODEOWNERS", "* @mallory\n.claude/** @clark\n.github/** @clark\n")
		}, "CODEOWNERS gate paths", Miss},
		{"later rule unowns a gate path", func(f fake, _ *Options) {
			f.file(".github/CODEOWNERS", "* @clark\n.github/** @clark\n.claude/** @clark\ngo.mod @clark\n.github/workflows/ @mallory\n")
		}, "CODEOWNERS owner", Miss},
		{"no codeowners", func(f fake, _ *Options) {
			delete(f, "/repos/o/r/contents/.github/CODEOWNERS?ref=main")
		}, "CODEOWNERS", Miss},
		{"repo secret", func(f fake, _ *Options) { f["/repos/o/r/actions/secrets"] = `{"total_count":2}` }, "secrets", Miss},
		{"env secret open to any branch", func(f fake, _ *Options) {
			f["/repos/o/r/environments/prod/deployment-branch-policies"] = `{"branch_policies":[]}`
		}, "secrets", Miss},
		{"env secret limited to another branch", func(f fake, _ *Options) {
			f["/repos/o/r/environments/prod/deployment-branch-policies"] = `{"branch_policies":[{"name":"dev"}]}`
		}, "secrets", Miss},
		{"workflow write on any ref", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "contents: read", "contents: write", 1))
		}, "workflows: token scope", Miss},
		{"id-token on a job", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "    runs-on: ubuntu-latest\n", "    permissions:\n      id-token: write\n    runs-on: ubuntu-latest\n", 1))
		}, "workflows: token scope", Miss},
		{"no permissions block, default write", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "permissions:\n  contents: read\n", "", 1))
			f["/repos/o/r/actions/permissions/workflow"] = `{"default_workflow_permissions":"write"}`
		}, "workflows: token scope", Miss},
		{"write job on the default branch only", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", "on:\n  push:\n    branches: [main]\njobs:\n  deploy:\n    permissions:\n      contents: write\n    runs-on: x\n    steps:\n      - run: echo\n")
		}, "workflows: token scope", Pass},
		{"write job gated by if on the ref", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", strings.Replace(ciYML, "    runs-on: ubuntu-latest\n", "    if: github.ref == 'refs/heads/main'\n    permissions:\n      contents: write\n    runs-on: ubuntu-latest\n", 1))
		}, "workflows: token scope", Review},
		{"pull_request_target checks out the head", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", "on: pull_request_target\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: x\n    steps:\n      - uses: actions/checkout@abc\n        with:\n          ref: ${{ github.event.pull_request.head.sha }}\n")
		}, "workflows: privileged triggers", Miss},
		{"issue_comment puts text in a shell", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", "on: issue_comment\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: x\n    steps:\n      - run: echo \"${{ github.event.comment.body }}\"\n")
		}, "workflows: privileged triggers", Miss},
		{"workflow_run with a plain checkout", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", "on:\n  workflow_run:\n    workflows: [ci]\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: x\n    steps:\n      - uses: actions/checkout@abc\n        with:\n          ref: refs/heads/main\n      - run: echo ${{ github.event.workflow_run.id }} ${{ secrets.X }}\n")
		}, "workflows: privileged triggers", Pass},
		{"workflow_run checkout of an expression it cannot read", func(f fake, _ *Options) {
			f.file(".github/workflows/ci.yml", "on: workflow_run\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: x\n    steps:\n      - uses: actions/checkout@abc\n        with:\n          ref: ${{ vars.REF }}\n")
		}, "workflows: privileged triggers", Review},
		{"workflow that does not parse", func(f fake, _ *Options) { f.file(".github/workflows/ci.yml", "on: [") }, "workflows: token scope", Miss},
		{"no loop.json", func(f fake, _ *Options) { delete(f, "/repos/o/r/contents/.claude/loop.json?ref=main") }, "loop.json", Miss},
		{"loop.json fails validate", func(f fake, _ *Options) { f.file(".claude/loop.json", `{"default_branch":"main"}`) }, "loop.json", Miss},
		{"loop.json default branch wrong", func(f fake, _ *Options) {
			f.file(".claude/loop.json", strings.Replace(loopJSON, `"default_branch": "main"`, `"default_branch": "trunk"`, 1))
		}, "loop.json", Miss},
		{"loop.json names an unknown builder", func(f fake, _ *Options) {
			f.file(".claude/loop.json", strings.Replace(loopJSON, `"tinker"`, `"ghost"`, 1))
		}, "loop.json", Miss},
		{"builder holds statuses write", func(f fake, _ *Options) {
			f["/apps/smtb-builder"] = `{"id":5,"slug":"smtb-builder","permissions":{"statuses":"write"}}`
		}, "builder tinker", Miss},
		{"builder App is another App", func(f fake, _ *Options) {
			f["/apps/smtb-builder"] = `{"id":6,"slug":"smtb-builder","permissions":{}}`
		}, "builder tinker", Miss},
		{"builder bot user unreadable", func(f fake, _ *Options) { delete(f, "/user/9") }, "builder tinker", Miss},
		{"builder bot user is not a bot", func(f fake, _ *Options) { f["/user/9"] = `{"id":9,"login":"someone"}` }, "builder tinker", Miss},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, o := good(), opts(t)
			tc.edit(f, &o)
			rep := Run(context.Background(), f, o)
			if got := status(rep, tc.check); got != tc.want {
				t.Fatalf("%s: %s, want %s; rows: %+v", tc.check, got, tc.want, rep.Rows)
			}
			if tc.want == Miss && rep.Misses() == 0 {
				t.Fatal("a miss left no misses")
			}
			for _, r := range rep.Rows {
				if r.Status == Miss && r.Fixer == "" {
					t.Errorf("%s missed with no one named to fix it", r.Check)
				}
			}
		})
	}
}

func TestOnlyTheEditedRowChanges(t *testing.T) {
	f := good()
	f["/repos/o/r/actions/secrets"] = `{"total_count":1}`
	rep := Run(context.Background(), f, opts(t))
	for _, r := range rep.Rows {
		if (r.Check == "secrets") != (r.Status == Miss) {
			t.Errorf("%s: %s", r.Check, r.Status)
		}
	}
}

func TestUnreadableRepoIsOneMiss(t *testing.T) {
	rep := Run(context.Background(), fake{}, opts(t))
	if len(rep.Rows) != 1 || rep.Rows[0].Status != Miss {
		t.Fatalf("%+v", rep.Rows)
	}
}

func TestReadFailuresAreMissesNotPasses(t *testing.T) {
	// Every path 404s but the repo itself: nothing may pass but the repo.
	rep := Run(context.Background(), fake{"/repos/o/r": `{"default_branch":"main"}`}, opts(t))
	for _, r := range rep.Rows {
		if r.Check != "repo" && !strings.HasPrefix(r.Check, "workflows:") && r.Status == Pass { // no workflows directory is no workflows
			t.Errorf("%s passed on nothing: %s", r.Check, r.Detail)
		}
	}
	if rep.Misses() == 0 {
		t.Fatal("no misses")
	}
}

func TestReportText(t *testing.T) {
	rep := &Report{Repo: "o/r", Rows: []Row{
		{Check: "a", Status: Pass},
		{Check: "b", Status: Miss, Detail: "bad", Fixer: FixAdmin},
		{Check: "c", Status: Review, Detail: "look"},
	}}
	var sb strings.Builder
	rep.Text(&sb)
	out := sb.String()
	for _, want := range []string{"[fix: repo admin]", "o/r: 1 miss, 1 to review"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	b, _ := json.Marshal(rep)
	if !strings.Contains(string(b), `"status":"miss"`) {
		t.Errorf("json: %s", b)
	}
	if rep.Ready() {
		t.Error("ready with a miss")
	}
}

func TestGlobs(t *testing.T) {
	for _, tc := range []struct {
		pat, path string
		want      bool
	}{
		{"*", "a/b/c", true},
		{".claude/**", ".claude/skills/x.md", true},
		{".claude/**", "x/.claude/y", false},
		{"/docs/", "docs/a.md", true},
		{"*.go", "a/b/c.go", true},
		{"go.mod", "sub/go.mod", true},
		{"/go.mod", "sub/go.mod", false},
		{"web/", "a/web/x", true},
		{"docs/*", "docs/a.md", true},
		{"docs/*", "docs/a/b.md", false},
		{"docs", "docs/a/b.md", true},
		{"/web/", "a/web/x", false},
	} {
		if got := coGlob(tc.pat).MatchString(tc.path); got != tc.want {
			t.Errorf("codeowners %q on %q = %v", tc.pat, tc.path, got)
		}
	}
	for _, tc := range []struct {
		pat, ref string
		want     bool
	}{
		{"refs/heads/b/**/*", "refs/heads/b/x", true},
		{"refs/heads/b/**/*", "refs/heads/b/a/x", true},
		{"refs/heads/b/**", "refs/heads/b/x", true},
		{"refs/heads/b/**", "refs/heads/b/a/x", false},
		{"refs/heads/*", "refs/heads/a/b", false},
	} {
		if got := refGlob(tc.pat).MatchString(tc.ref); got != tc.want {
			t.Errorf("ruleset %q on %q = %v", tc.pat, tc.ref, got)
		}
	}
	for _, p := range []string{"*", ".claude/**", "go.mod", "**/package.json"} {
		if !coGlob(p).MatchString(probePath(p)) {
			t.Errorf("probe %q does not match %q", probePath(p), p)
		}
	}
}

func TestPrivilegedTriggerCases(t *testing.T) {
	wf := func(on, step string) string {
		return "on: " + on + "\npermissions:\n  contents: read\njobs:\n  j:\n    runs-on: x\n    steps:\n" + step
	}
	cases := []struct {
		name, yml, want string
	}{
		{"issues title in a shell", wf("issues", "      - run: echo \"${{ github.event.issue.title }}\"\n"), Miss},
		{"discussion body in a shell", wf("discussion", "      - run: echo \"${{ github.event.discussion.body }}\"\n"), Miss},
		{"discussion_comment in a shell", wf("discussion_comment", "      - run: echo \"${{ github.event.comment.body }}\"\n"), Miss},
		{"issues, a number only", wf("issues", "      - run: echo ${{ github.event.issue.number }}\n"), Pass},
		{"issue_comment body in github-script", wf("issue_comment", "      - uses: actions/github-script@abc\n        with:\n          script: |\n            console.log(`${{ github.event.comment.body }}`)\n"), Miss},
		{"event text in another action's input", wf("issue_comment", "      - uses: some/action@abc\n        with:\n          title: ${{ github.event.comment.body }}\n"), Review},
		{"github-script with no event text", wf("issues", "      - uses: actions/github-script@abc\n        with:\n          script: console.log(context.payload.issue.number)\n"), Pass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := good()
			f.file(".github/workflows/ci.yml", tc.yml)
			rep := Run(context.Background(), f, opts(t))
			if got := status(rep, "workflows: privileged triggers"); got != tc.want {
				t.Fatalf("%s, want %s; %+v", got, tc.want, rep.Rows)
			}
		})
	}
}

// TestTriggersAnyoneCanFire covers commit_comment, gollum and fork: like
// issue_comment, a stranger fires them and they run with the base repo's
// secrets.
func TestTriggersAnyoneCanFire(t *testing.T) {
	const row = "workflows: privileged triggers"
	checkout := func(key, expr string) string {
		return "      - uses: actions/checkout@abc\n        with:\n          " + key + ": ${{ " + expr + " }}\n"
	}
	run := func(expr string) string { return "      - run: echo \"${{ " + expr + " }}\"\n" }
	for _, tc := range []struct{ name, on, step, want, detail string }{
		{"comment body in a shell", "commit_comment", run("github.event.comment.body"), Miss,
			".github/workflows/ci.yml: job j step 1 puts github.event.comment.body in a shell"},
		{"wiki page title in a shell", "gollum", run("github.event.pages[0].title"), Miss,
			".github/workflows/ci.yml: job j step 1 puts github.event.pages[0].title in a shell"},
		{"fork's name in a shell", "fork", run("github.event.forkee.full_name"), Miss,
			".github/workflows/ci.yml: job j step 1 puts github.event.forkee.full_name in a shell"},
		{"the commented commit checked out", "commit_comment", checkout("ref", "github.event.comment.commit_id"), Miss,
			".github/workflows/ci.yml: job j step 1 checks out branch code"},
		{"the fork checked out", "fork", checkout("repository", "github.event.forkee.full_name"), Miss,
			".github/workflows/ci.yml: job j step 1 checks out branch code"},
		{"beside a trigger that is safe", "[push, commit_comment]", run("github.event.comment.body"), Miss, "job j step 1"},
	} {
		f := good()
		f.file(".github/workflows/ci.yml", wf(tc.on, tc.step))
		rep := Run(context.Background(), f, opts(t))
		i := slices.IndexFunc(rep.Rows, func(r Row) bool { return r.Check == row })
		if i < 0 || rep.Rows[i].Status != tc.want || !strings.Contains(rep.Rows[i].Detail, tc.detail) {
			t.Errorf("%s: want %s with %q; %+v", tc.name, tc.want, tc.detail, rep.Rows)
		}
	}
	for _, on := range []string{"commit_comment", "gollum", "fork"} {
		for _, tc := range []struct{ name, steps, want string }{
			{"a step output in a shell", run("steps.a.outputs.title"), Review},
			{"nothing from the event", "      - uses: actions/checkout@abc\n      - run: make docs\n", Pass},
		} {
			f := good()
			f.file(".github/workflows/ci.yml", wf(on, tc.steps))
			if got := status(Run(context.Background(), f, opts(t)), row); got != tc.want {
				t.Errorf("%s, %s: %s, want %s", on, tc.name, got, tc.want)
			}
		}
	}
}

func TestCodeownersSingleStarDoesNotOwnBelow(t *testing.T) {
	f := good()
	f.file(".github/CODEOWNERS", "* @clark\n.claude/** @clark\n.github/* @clark\ngo.mod @clark\n")
	rep := Run(context.Background(), f, opts(t))
	// .github/workflows/ci.yml has no owner under ".github/*", so the gate path fails.
	if got := status(rep, "CODEOWNERS gate paths"); got != Pass {
		// the catch-all "*" still owns .github/workflows/ci.yml, so this passes
		t.Fatalf("catch-all should still own it: %s", got)
	}
	f.file(".github/CODEOWNERS", "* @mallory\n.claude/** @clark\n.github/* @clark\ngo.mod @clark\n")
	rep = Run(context.Background(), f, opts(t))
	if got := status(rep, "CODEOWNERS gate paths"); got != Miss {
		t.Fatalf(".github/* must not own .github/probe/x: %s", got)
	}
}

func TestLoopProblemsNeverLeaveFalsePasses(t *testing.T) {
	// No loop.json: the lanes are unknown, so lock and bypass rows are reviews.
	f := good()
	delete(f, "/repos/o/r/contents/.claude/loop.json?ref=main")
	rep := Run(context.Background(), f, opts(t))
	for _, c := range []string{"branch locks", "builder bypass"} {
		if got := status(rep, c); got != Review {
			t.Errorf("%s without loop.json: %s", c, got)
		}
	}
	if status(rep, "tag lock") != Pass {
		t.Error("tag lock does not depend on loop.json")
	}
	// A loop.json that parses but has the wrong default branch still names
	// its builders, so the bypass check runs and finds the bypass.
	f = good()
	f.file(".claude/loop.json", strings.Replace(loopJSON, `"default_branch": "main"`, `"default_branch": "trunk"`, 1))
	f["/repos/o/r/rulesets/2?includes_parents=true"] = strings.Replace(lockRuleset, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"Integration"}]`, 1)
	rep = Run(context.Background(), f, opts(t))
	if status(rep, "loop.json") != Miss || status(rep, "builder bypass") != Miss {
		t.Errorf("%+v", rep.Rows)
	}
}

func TestPullRequestSafeBaseCheckoutAndFilters(t *testing.T) {
	f := good()
	f.file(".github/workflows/ci.yml", "on: pull_request_target\npermissions:\n  contents: read\njobs:\n  test:\n    runs-on: x\n    steps:\n      - uses: actions/checkout@abc\n        with:\n          ref: ${{ github.event.pull_request.base.sha }}\n")
	rep := Run(context.Background(), f, opts(t))
	if got := status(rep, "workflows: privileged triggers"); got != Pass {
		t.Errorf("base checkout: %s", got)
	}
	f = good()
	f.file(".github/workflows/ci.yml", "on:\n  pull_request:\n    paths: ['**.go']\npermissions:\n  contents: read\njobs:\n  extra:\n    runs-on: x\n    steps:\n      - run: echo\n")
	rep = Run(context.Background(), f, opts(t))
	if got := status(rep, "required checks"); got != Review {
		t.Errorf("path-filtered job: %s", got)
	}
}

func TestReviewRowsAreDeterministic(t *testing.T) {
	f := good()
	var extra strings.Builder
	for _, n := range []string{"d", "b", "e", "a", "c"} {
		extra.WriteString("  " + n + ":\n    if: github.ref == 'refs/heads/main'\n    runs-on: x\n    steps:\n      - run: echo\n")
	}
	f.file(".github/workflows/ci.yml", ciYML+extra.String())
	first := Run(context.Background(), f, opts(t))
	for range 20 {
		rep := Run(context.Background(), f, opts(t))
		a, _ := json.Marshal(first)
		b, _ := json.Marshal(rep)
		if string(a) != string(b) {
			t.Fatalf("report changed between runs:\n%s\n%s", a, b)
		}
	}
}

func TestEventTextInOtherForms(t *testing.T) {
	for _, expr := range []string{
		"toJSON(github.event)", "github.event['comment']['body']", "inputs['x']", "github['event'].issue", "github.head_ref",
	} {
		f := good()
		f.file(".github/workflows/ci.yml", "on: issue_comment\npermissions:\n  contents: read\njobs:\n  j:\n    runs-on: x\n    steps:\n      - run: echo '${{ "+expr+" }}'\n")
		if got := status(Run(context.Background(), f, opts(t)), "workflows: privileged triggers"); got != Miss {
			t.Errorf("%s: %s", expr, got)
		}
	}
}

// wf is a workflow with read scope and one job holding the steps.
func wf(on, steps string) string {
	return "on: " + on + "\npermissions:\n  contents: read\njobs:\n  j:\n    runs-on: x\n    steps:\n" + steps
}

func TestCIOnPushIsRequired(t *testing.T) {
	for _, tc := range []struct{ on, want string }{
		{"push", Miss},
		{"[push]", Miss},
		{"\n  push:\n    branches: ['**']", Miss},
		{"\n  push:\n    branches: ['builders/**']", Miss},
		{"\n  push:\n    branches: ['builders/tinker/9*']", Review},
		{"\n  push:\n    branches-ignore: [main]", Review},
		{"\n  push:\n    paths: ['**.go']", Review},
		{"\n  push:\n    branches: [main]", Pass},
		{"\n  push:\n    branches: ['release/**']", Pass},
		{"\n  push:\n    tags: ['v*']", Pass},
	} {
		f := good()
		f.file(".github/workflows/ci.yml", wf(tc.on, "      - run: make lint\n"))
		if got := status(Run(context.Background(), f, opts(t)), "required checks"); got != tc.want {
			t.Errorf("on %q: %s, want %s", tc.on, got, tc.want)
		}
	}
}

func TestIndirectAndCheckoutCases(t *testing.T) {
	for _, tc := range []struct{ name, yml, want string }{
		{"review body", wf("pull_request_review", "      - run: echo \"${{ github.event.review.body }}\"\n"), Miss},
		{"review comment", wf("pull_request_review_comment", "      - run: echo \"${{ github.event.comment.body }}\"\n"), Miss},
		{"gh pr checkout", wf("issue_comment", "      - run: gh pr checkout ${{ github.event.issue.number }} && make test\n"), Miss},
		{"git fetch of a pull ref", wf("issue_comment", "      - run: git fetch origin pull/1/head\n"), Review},
		{"env expression", wf("issues", "      - run: echo \"${{ env.TITLE }}\"\n"), Review},
		{"step output", wf("issues", "      - run: echo ${{ steps.a.outputs.title }}\n"), Review},
		{"needs output in a script", wf("issues", "      - uses: actions/github-script@abc\n        with:\n          script: f('${{ needs.a.outputs.title }}')\n"), Review},
		{"toJson as GitHub spells it", wf("issues", "      - run: echo '${{ toJson(github) }}'\n"), Miss},
		{"an env variable read by the shell", wf("issues", "      - run: echo \"$TITLE\"\n"), Pass},
	} {
		f := good()
		f.file(".github/workflows/ci.yml", tc.yml)
		if got := status(Run(context.Background(), f, opts(t)), "workflows: privileged triggers"); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestWhatCannotBeSeenNeverPasses(t *testing.T) {
	const lock = "/repos/o/r/rulesets/2?includes_parents=true"
	exclude := func(more string) string {
		return strings.Replace(lockRuleset, `"~DEFAULT_BRANCH",`, `"~DEFAULT_BRANCH",`+more+`,`, 1)
	}
	for _, tc := range []struct {
		name  string
		edit  func(f fake)
		check string
		want  string
	}{
		{"bypass list hidden", func(f fake) { f[lock] = strings.Replace(lockRuleset, `,"bypass_actors":[]`, "", 1) }, "builder bypass", Review},
		{"top-level branches left out", func(f fake) { f[lock] = exclude(`"refs/heads/*"`) }, "branch locks", Miss},
		{"a tree left out", func(f fake) { f[lock] = exclude(`"refs/heads/dev/**/*"`) }, "branch locks", Review},
		{"no lock includes every branch", func(f fake) {
			f[lock] = strings.Replace(lockRuleset, `"~ALL"`, `"refs/heads/doctor-probe","refs/heads/**/doctor-probe*","refs/heads/doctor-probe/*"`, 1)
		}, "branch locks", Review},
		{"left out but locked by another", func(f fake) {
			f[lock] = exclude(`"refs/heads/claude/**"`)
			f["/repos/o/r/rulesets?includes_parents=true&per_page=100"] = `[{"id":1},{"id":2},{"id":3},{"id":4}]`
			f["/repos/o/r/rulesets/4?includes_parents=true"] = strings.Replace(lockRuleset,
				`"include":["~ALL"],"exclude":["~DEFAULT_BRANCH","refs/heads/builders/tinker/**"]`, `"include":["refs/heads/claude/**"],"exclude":[]`, 1)
		}, "branch locks", Pass},
		{"a builder chuck.yaml does not list", func(f fake) {
			f.file(".claude/loop.json", strings.Replace(loopJSON, `"tinker"`, `"tinker", "ghost"`, 1))
		}, "builder bypass", Review},
		{"risk paths unknown", func(f fake) { delete(f, "/repos/o/r/contents/.claude/loop.json?ref=main") }, "CODEOWNERS gate paths", Review},
		{"organization secret", func(f fake) { f["/repos/o/r/actions/organization-secrets"] = `{"total_count":1}` }, "secrets", Miss},
		{"organization secrets unreadable", func(f fake) { delete(f, "/repos/o/r/actions/organization-secrets") }, "secrets", Miss},
		{"a user's repo has no organization secrets", func(f fake) {
			f["/repos/o/r"] = `{"default_branch":"main","owner":{"type":"User"}}`
			delete(f, "/repos/o/r/actions/organization-secrets")
		}, "secrets", Pass},
	} {
		f := good()
		tc.edit(f)
		rep := Run(context.Background(), f, opts(t))
		if got := status(rep, tc.check); got != tc.want {
			t.Errorf("%s: %s, want %s; %+v", tc.name, got, tc.want, rep.Rows)
		}
	}
}

func TestDefaultBranchTriggersMayHoldWrite(t *testing.T) {
	for on, want := range map[string]string{
		"issue_comment": Pass, "issues": Pass, "workflow_run": Pass, "pull_request_target": Pass,
		"pull_request_review": Miss, "pull_request_review_comment": Miss, "[issues, pull_request]": Miss,
		"commit_comment": Miss, "gollum": Miss, "fork": Miss,
	} {
		f := good()
		f.file(".github/workflows/ci.yml", strings.Replace(wf(on, "      - run: echo\n"), "contents: read", "id-token: write", 1))
		if got := status(Run(context.Background(), f, opts(t)), "workflows: token scope"); got != want {
			t.Errorf("on %s: %s, want %s", on, got, want)
		}
	}
}

func TestTagLockGapsAndGateBypass(t *testing.T) {
	const tags, gate = "/repos/o/r/rulesets/3?includes_parents=true", "/repos/o/r/rulesets/1?includes_parents=true"
	for name, edit := range map[string]string{
		"a pattern left out":    strings.Replace(tagRuleset, `"exclude":[]`, `"exclude":["refs/tags/v*"]`, 1),
		"only one level locked": strings.Replace(tagRuleset, `"~ALL"`, `"refs/tags/*"`, 1),
	} {
		f := good()
		f[tags] = edit
		if got := status(Run(context.Background(), f, opts(t)), "tag lock"); got != Review {
			t.Errorf("%s: %s", name, got)
		}
	}
	const row = "default branch: no bypass actors"
	bypass := strings.Replace(gateRuleset, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":77,"actor_type":"Integration"}]`, 1)
	f := good()
	f[gate] = bypass
	if got := status(Run(context.Background(), f, opts(t)), row); got != Miss {
		t.Errorf("chuck-gated with a bypass actor: %s", got)
	}
	o := opts(t)
	o.Gate = GateOwner
	if got := status(Run(context.Background(), f, o), row); got != Review {
		t.Errorf("owner-reviewed with a bypass actor: %s", got)
	}
	// org-setup's one bypass passes the chuck gate, and only that gate.
	f[gate] = strings.Replace(gateRuleset, `"bypass_actors":[]`, `"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"pull_request"}]`, 1)
	if got := status(Run(context.Background(), f, opts(t)), row); got != Pass {
		t.Errorf("chuck-gated with the admin bypass: %s", got)
	}
	for _, r := range Run(context.Background(), f, opts(t)).Rows {
		if r.Check == row && !strings.Contains(r.Detail, "repository admins may") {
			t.Errorf("the pass hides the bypass: %q", r.Detail)
		}
	}
	if got := status(Run(context.Background(), f, o), row); got != Review {
		t.Errorf("owner-reviewed with the admin bypass: %s", got)
	}
	f[gate] = strings.Replace(gateRuleset, `,
 "bypass_actors":[]`, "", 1)
	if got := status(Run(context.Background(), f, opts(t)), row); got != Review {
		t.Errorf("hidden bypass list: %s", got)
	}
}

func TestRequiredChecksAndTriggerFilters(t *testing.T) {
	// The job "test" is required, "lint" is not.
	for _, tc := range []struct{ on, job, want string }{
		{"\n  pull_request:\n    paths: ['**.go']", "test", Review},
		{"\n  pull_request:\n    paths-ignore: ['docs/**']", "test", Review},
		{"\n  pull_request:\n    types: [labeled]", "test", Review},
		{"\n  pull_request:\n    branches: [release]", "test", Review},
		{"\n  pull_request:\n    paths: ['**.go']\n  push:", "test", Pass},
		{"\n  pull_request:\n    branches: [main]", "test", Pass},
		{"\n  pull_request:\n    branches: [main]", "lint", Miss},
		{"\n  pull_request:\n    types: [opened, synchronize, reopened]", "lint", Miss},
		{"\n  pull_request:\n    branches-ignore: [release]", "lint", Miss},
		{"\n  pull_request:\n    branches: [release]", "lint", Pass},
		{"\n  pull_request:\n    branches: ['**', '!main']", "lint", Pass},
		{"\n  pull_request:\n    branches-ignore: [main]", "lint", Pass},
		{"\n  pull_request:\n    paths: ['**.go']", "lint", Review},
	} {
		f := good()
		f.file(".github/workflows/ci.yml", strings.Replace(wf(tc.on, "      - run: make "+tc.job+"\n"), "  j:\n", "  "+tc.job+":\n", 1))
		if got := status(Run(context.Background(), f, opts(t)), "required checks"); got != tc.want {
			t.Errorf("%s on %q: %s, want %s", tc.job, tc.on, got, tc.want)
		}
	}
}

func TestChuckGateAllowsNoRequiredApproval(t *testing.T) {
	for _, edit := range [][2]string{
		{`"required_approving_review_count":0`, `"required_approving_review_count":1`},
		{`"require_last_push_approval":false`, `"require_last_push_approval":true`},
	} {
		f := good()
		f["/repos/o/r/rulesets/1?includes_parents=true"] = strings.Replace(gateRuleset, edit[0], edit[1], 1)
		if got := status(Run(context.Background(), f, opts(t)), "default branch: gate chuck-gated"); got != Miss {
			t.Errorf("%s: %s", edit[1], got)
		}
	}
}

func TestChuckGateOwnsTheLiveCodeowners(t *testing.T) {
	const rules = ".claude/** @clark\n.github/** @clark\ngo.mod @clark\n"
	for _, loc := range []string{"CODEOWNERS", "docs/CODEOWNERS"} {
		for _, tc := range []struct{ content, want string }{
			{rules, Miss},
			{rules + "/" + loc + " @clark\n", Pass},
		} {
			f := good()
			delete(f, "/repos/o/r/contents/.github/CODEOWNERS?ref=main")
			f.file(loc, tc.content)
			if got := status(Run(context.Background(), f, opts(t)), "CODEOWNERS gate paths"); got != tc.want {
				t.Errorf("%s %q: %s, want %s", loc, tc.content, got, tc.want)
			}
		}
	}
}

// The chuck gate `chuck repo org-setup` makes lets admins merge a pull
// request past it, and nothing else does (#114).
func TestAdminPullRequestBypass(t *testing.T) {
	for _, tc := range []struct {
		actors string
		want   bool
	}{
		{`[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"pull_request"}]`, true},
		{`[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}]`, false},
		{`[{"actor_id":4,"actor_type":"RepositoryRole","bypass_mode":"pull_request"}]`, false},
		{`[{"actor_id":5,"actor_type":"Integration","bypass_mode":"pull_request"}]`, false},
		{`[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"pull_request"},{"actor_id":7,"actor_type":"Integration","bypass_mode":"pull_request"}]`, false},
		{`[]`, false},
	} {
		var rs ruleset
		if err := json.Unmarshal([]byte(`{"bypass_actors":`+tc.actors+`}`), &rs); err != nil {
			t.Fatal(err)
		}
		if got := adminPullRequestsOnly(rs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.actors, got, tc.want)
		}
	}
}
