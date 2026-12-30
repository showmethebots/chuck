package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
)

// addRun is one `chuck repo add` against a fake GitHub.
type addRun struct {
	code           int
	stdout, stderr string
	// calls is every request the fake got, as "METHOD /path".
	calls []string
}

// repoAdd runs the command on acme/app, whose root holds the files named;
// a nil root is a repo GitHub does not show.
func repoAdd(t *testing.T, root []string, args ...string) addRun {
	t.Helper()
	var out addRun
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out.calls = append(out.calls, r.Method+" "+r.URL.Path)
		var body any
		switch p := r.URL.Path; {
		case p == "/login/device/code":
			body = map[string]any{"device_code": "d", "user_code": "AB-CD", "verification_uri": "https://github.com/login/device", "expires_in": 900, "interval": 1}
		case p == "/login/oauth/access_token":
			body = map[string]any{"access_token": "t"}
		case p == "/applications/id/token":
			w.WriteHeader(http.StatusNoContent)
			return
		case root != nil && p == "/repos/acme/app":
			body = map[string]any{"default_branch": "main", "allow_auto_merge": false, "owner": map[string]any{"type": "Organization"}}
		case root != nil && p == "/repos/acme/app/commits":
			body = []map[string]any{{"sha": "c0"}}
		case root != nil && p == "/repos/acme/app/contents":
			list := []map[string]any{}
			for _, n := range root {
				list = append(list, map[string]any{"name": n})
			}
			body = list
		case root != nil && p == "/repos/acme/app/contents/.github/CODEOWNERS":
			body = map[string]any{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("* @old\n"))}
		case root != nil && (p == "/repos/acme/app/properties/values" || p == "/repos/acme/app/labels"):
			body = []any{}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	old := newSetupApp
	defer func() { newSetupApp = old }()
	newSetupApp = func(c config.SetupApp) *setupapp.App {
		return &setupapp.App{ClientID: c.ClientID, ClientSecret: c.ClientSecret, GitHubURL: srv.URL, APIURL: srv.URL,
			Sleep: func(context.Context, time.Duration) error { return nil }}
	}
	env := map[string]string{"CHUCK_SETUP_CLIENT_ID": "id", "CHUCK_SETUP_CLIENT_SECRET": "s"}
	var stdout, stderr strings.Builder
	out.code = runRepo(context.Background(), append([]string{"add"}, args...),
		func(k string) string { return env[k] }, "../../config", &stdout, &stderr)
	out.stdout, out.stderr = stdout.String(), stderr.String()
	return out
}

// planned is the content the output gives for path.
func (r addRun) planned(t *testing.T, path string) string {
	t.Helper()
	_, rest, ok := strings.Cut(r.stdout, "----- "+path+" (")
	_, rest, ok2 := strings.Cut(rest, " -----\n")
	body, _, ok3 := strings.Cut(rest, "----- end of "+path+" -----")
	if !ok || !ok2 || !ok3 {
		t.Fatalf("no %s in:\n%s\n%s", path, r.stdout, r.stderr)
	}
	return body
}

func (r addRun) loop(t *testing.T) *config.Loop {
	t.Helper()
	l, err := config.ParseLoop([]byte(r.planned(t, config.LoopFile)))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// onlyReads fails on any request that could change the repo, and on a
// sign-in left unrevoked.
func (r addRun) onlyReads(t *testing.T) {
	t.Helper()
	signIn := []string{"POST /login/device/code", "POST /login/oauth/access_token", "DELETE /applications/id/token"}
	for _, c := range r.calls {
		if !strings.HasPrefix(c, "GET ") && !slices.Contains(signIn, c) {
			t.Errorf("a plan wrote: %s", c)
		}
	}
	if len(r.calls) == 0 || r.calls[len(r.calls)-1] != signIn[2] {
		t.Errorf("calls %v, want the revoke last", r.calls)
	}
}

func TestRepoAddDefaults(t *testing.T) {
	r := repoAdd(t, []string{"go.mod"}, "acme/app")
	if r.code != 0 || !strings.Contains(r.stderr, "AB-CD") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	r.onlyReads(t)
	// Doctor's table comes before the plan.
	before, plan, ok := strings.Cut(r.stdout, "Plan for acme/app\n")
	if !ok || !strings.HasPrefix(before, "Before:\nCHECK") || !strings.Contains(before, "acme/app: ") {
		t.Errorf("no doctor table before the plan:\n%s", r.stdout)
	}
	for _, want := range []string{
		"Stack: go (guessed from the repo's files)\n", "  priority:p0\n", "  loop:ready\n",
		"Allow auto-merge: turn on\n", "merge-gate: not set -> chuck\n",
		"----- .github/CODEOWNERS (changes the repo's) -----\n", "----- .github/workflows/ci.yml (new file) -----\n",
		"Nothing was changed. Run again with --apply",
	} {
		if !strings.Contains(plan, want) {
			t.Errorf("no %q in:\n%s", want, plan)
		}
	}
	if strings.Contains(plan, "builder:") {
		t.Errorf("a builder label with no builder:\n%s", plan)
	}
	l := r.loop(t)
	if !l.AutoMerge || len(l.Builders) != 0 || !l.MergeOnly() ||
		l.WIPLimit != 1 || l.Limits.StaleHours != 12 || l.Limits.ReviewRounds != 3 || l.MergeMethod != "SQUASH" ||
		l.Models["intake"] != "claude-opus-5-6" || l.Models["default"] != "claude-sonnet-5-6" || len(l.Models) != 2 {
		t.Errorf("loop.json %+v", l)
	}
}

func TestRepoAddAgentFiles(t *testing.T) {
	r := repoAdd(t, []string{"go.mod"}, "acme/app")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	version, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	// The lock and the agent files in full, the skill files by name.
	if got := r.planned(t, preset.SkillsLock); got != string(skills[0].Data) {
		t.Errorf("lock:\n%s", got)
	}
	for _, path := range []string{preset.AgentsFile, preset.ClaudeFile, preset.ProfileFile} {
		r.planned(t, path)
	}
	for _, s := range skills[1:] {
		if !strings.Contains(r.stdout, "  "+s.Path+" (new file)\n") {
			t.Errorf("no %s in:\n%s", s.Path, r.stdout)
		}
	}
	if !strings.Contains(r.stdout, "agent-skills "+version) || strings.Contains(r.stdout, "----- "+preset.SkillsDir+"/") {
		t.Errorf("skills:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "Kept") {
		t.Errorf("kept files in a repo with none:\n%s", r.stdout)
	}
}

func TestRepoAddStack(t *testing.T) {
	for _, c := range []struct {
		root []string
		args []string
		want string
	}{
		{[]string{"go.mod", "package.json"}, nil, "Stack: go (guessed from the repo's files)"},
		{[]string{"package.json", "wrangler.jsonc"}, nil, "Stack: worker (guessed from the repo's files)"},
		{[]string{"package.json"}, nil, "Stack: node (guessed from the repo's files)"},
		{[]string{"README.md"}, nil, "Stack: static (guessed from the repo's files)"},
		{[]string{"go.mod"}, []string{"--stack", "node"}, "Stack: node (as asked)"},
	} {
		r := repoAdd(t, c.root, append(c.args, "acme/app")...)
		if r.code != 0 || !strings.Contains(r.stdout, c.want) {
			t.Errorf("%v %v: exit %d, no %q in:\n%s%s", c.root, c.args, r.code, c.want, r.stdout, r.stderr)
		}
	}
}

func TestRepoAddFlags(t *testing.T) {
	r := repoAdd(t, []string{"go.mod"}, "--test", "make check", "--builder", "tinker",
		"--risk", "secrets/**", "--risk", "billing/**", "--model-intake", "claude-haiku-5-5",
		"--model", "claude-opus-5-5", "--wip", "3", "--stale", "48", "acme/app")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	r.onlyReads(t)
	if ci := r.planned(t, preset.CIFile); !strings.Contains(ci, `run: "make check"`) {
		t.Errorf("ci.yml:\n%s", ci)
	}
	l, owners := r.loop(t), r.planned(t, preset.CodeownersFile)
	for _, g := range []string{"secrets/**", "billing/**", "**/go.mod"} {
		if !slices.Contains(l.RiskPaths, g) || !strings.Contains(owners, "/"+g+" @cwinters8\n") {
			t.Errorf("risk path %s: loop.json %v, CODEOWNERS:\n%s", g, l.RiskPaths, owners)
		}
	}
	if !slices.Equal(l.Builders, []string{"tinker"}) || l.WIPLimit != 3 || l.Limits.StaleHours != 48 ||
		l.Models["intake"] != "claude-haiku-5-5" || l.Models["default"] != "claude-opus-5-5" {
		t.Errorf("loop.json %+v", l)
	}
	// The new labels have no ids yet, so the plan says they are added.
	if !strings.Contains(r.stdout, "  builder:tinker\n") || !strings.Contains(r.stdout, "also gets, under \"labels\"") {
		t.Errorf("no builder label or pins note:\n%s", r.stdout)
	}
}

func TestRepoAddGate(t *testing.T) {
	r := repoAdd(t, []string{"go.mod"}, "--gate", "chuck", "--risk", "secrets/**", "acme/app")
	owners := r.planned(t, preset.CodeownersFile)
	for _, p := range append([]string{".claude/**", ".github/**"}, r.loop(t).RiskPaths...) {
		if !strings.Contains(owners, "/"+p+" @cwinters8\n") {
			t.Errorf("CODEOWNERS lacks %s:\n%s", p, owners)
		}
	}
	// The repo's own rule for every file is kept, and said to hold chuck.
	if !strings.HasSuffix(owners, "\n* @old @cwinters8\n") || !strings.Contains(r.stdout, "Note: A code owner rule for every file stays") {
		t.Errorf("CODEOWNERS:\n%s", owners)
	}

	r = repoAdd(t, []string{"go.mod"}, "--gate", "owner", "acme/app")
	if owners := r.planned(t, preset.CodeownersFile); owners != "* @cwinters8\n* @old @cwinters8\n" {
		t.Errorf("CODEOWNERS %q", owners)
	}
	if !strings.Contains(r.stdout, "merge-gate: not set -> owner\n") || r.loop(t).AutoMerge {
		t.Errorf("owner gate:\n%s", r.stdout)
	}
}

func TestRepoAddBadFlags(t *testing.T) {
	for flag, args := range map[string][]string{
		"--stack":   {"--stack", "rust"},
		"--gate":    {"--gate", "me"},
		"--builder": {"--builder", "nobody"},
		"-builder":  {"--builder", "tinker", "--builder", "usher"},
		"--deploy":  {"--deploy"},
		"--wip":     {"--wip", "0"},
	} {
		r := repoAdd(t, []string{"go.mod"}, append(args, "acme/app")...)
		if r.code == 0 || !strings.Contains(r.stderr, flag) || len(r.calls) != 0 || r.stdout != "" {
			t.Errorf("%v: exit %d, calls %v, stderr %s", args, r.code, r.calls, r.stderr)
		}
	}
	// A flag after the repo would be ignored, so it is a usage error.
	if r := repoAdd(t, []string{"go.mod"}, "acme/app", "--gate", "owner"); r.code != 2 || len(r.calls) != 0 {
		t.Errorf("flag after the repo: exit %d, calls %v", r.code, r.calls)
	}
}

func TestRepoAddNoRepo(t *testing.T) {
	r := repoAdd(t, nil, "acme/app")
	if r.code == 0 || r.stdout != "" || !strings.Contains(r.stderr, "the repo does not exist, or you cannot see it") {
		t.Errorf("exit %d, stdout %q, stderr %s", r.code, r.stdout, r.stderr)
	}
	r.onlyReads(t)
}
