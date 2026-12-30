package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp/repotest"
)

func missing() *repotest.Repo {
	repo := repotest.Empty()
	repo.Missing = true
	return repo
}

// repoNew runs `chuck repo new` with args on acme/app, and fails if it wrote
// anything or left the sign-in unrevoked.
func repoNew(t *testing.T, repo *repotest.Repo, args ...string) addRun {
	t.Helper()
	var out addRun
	srv := setupServer(t, repo, "ann", &out.calls)
	var stdout, stderr strings.Builder
	out.code = repoAt(srv.URL, append(append([]string{"new"}, args...), "acme/app"), &stdout, &stderr)
	out.stdout, out.stderr = stdout.String(), stderr.String()
	if len(out.calls) > 0 {
		out.onlyReads(t)
	}
	return out
}

func (r addRun) wants(t *testing.T, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(r.stdout, w) {
			t.Errorf("no %q in:\n%s\n%s", w, r.stdout, r.stderr)
		}
	}
}

func TestRepoNew(t *testing.T) {
	r := repoNew(t, missing(), "--stack", "go")
	if r.code != 0 || !strings.Contains(r.stderr, "enter AB-CD") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	r.wants(t, "Plan for acme/app\nStack: go (as asked)\n", "\nRepo to create: private, default branch main\n",
		"\nAllow auto-merge: turn on\n", "\nmerge-gate: set to chuck\n", "  priority:p0\n", "  loop:ready\n",
		"\nSeed commit: \"Set up chuck\", one commit pushed straight to main, with no pull request\n",
		"Nothing was changed. Run again with --apply")
	if strings.Contains(r.stdout, "builder:") || strings.Contains(r.stdout, "ull request into") {
		t.Errorf("a builder label or a setup pull request:\n%s", r.stdout)
	}

	version, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{preset.CIFile, preset.CodeownersFile, config.LoopFile, preset.AgentsFile, preset.ClaudeFile, preset.ProfileFile} {
		r.planned(t, p)
	}
	if r.planned(t, preset.SkillsLock) != string(skills[0].Data) {
		t.Error("the skills lock is not chuck's")
	}
	r.wants(t, "agent-skills "+version)
	for _, s := range skills[1:] {
		r.wants(t, "  "+s.Path+" (new file)\n")
	}
	// What the repo is told of itself is true of a new one.
	r.wants(t, "chuck's setup wrote", "`acme/app`, private.")

	owners, l := r.planned(t, preset.CodeownersFile), r.loop(t)
	for _, p := range append([]string{".claude/**", ".github/**"}, l.RiskPaths...) {
		if !strings.Contains(owners, "/"+p+" @cwinters8\n") {
			t.Errorf("CODEOWNERS lacks %s:\n%s", p, owners)
		}
	}
	if l.DefaultBranch != "main" || !l.AutoMerge {
		t.Errorf("loop.json %+v", l)
	}
}

func TestRepoNewFlags(t *testing.T) {
	r := repoNew(t, missing(), "--stack", "node", "--public", "--gate", "owner", "--builder", "tinker")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	r.wants(t, "\nRepo to create: public, default branch main\n", "\nmerge-gate: set to owner\n", "`acme/app`, public.",
		"  builder:tinker\n", "the ids GitHub gives these labels when they are made: builder:tinker, priority:p0")
	if owners := r.planned(t, preset.CodeownersFile); owners != "* @cwinters8\n" {
		t.Errorf("CODEOWNERS %q", owners)
	}
	if l := r.loop(t); !slices.Equal(l.Builders, []string{"tinker"}) || l.AutoMerge {
		t.Errorf("loop.json %+v", l)
	}
}

func TestRepoNewBadFlags(t *testing.T) {
	for want, args := range map[string][]string{
		"--stack: Choose worker, node, go or static":    nil,
		"--stack: Choose worker, node, go or static: a": {"--stack", "rust"},
		`no builder named "nobody"`:                     {"--stack", "go", "--builder", "nobody"},
		"--deploy: Creating a repo does not supp":       {"--stack", "go", "--deploy"},
	} {
		r := repoNew(t, missing(), args...)
		if r.code == 0 || !strings.Contains(r.stderr, want) || len(r.calls) != 0 || r.stdout != "" {
			t.Errorf("%v: exit %d, calls %v, stderr %s", args, r.code, r.calls, r.stderr)
		}
	}
	// GitHub would make each of these under another name.
	for _, name := range []string{"a b", "app!", "app.git", ".."} {
		var stdout, stderr strings.Builder
		if code := repoAt("http://127.0.0.1:1", []string{"new", "--stack", "go", "acme/" + name}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "owner/name: ") {
			t.Errorf("%q: exit %d, %s", name, code, stderr.String())
		}
	}
}

func TestRepoNewRefusals(t *testing.T) {
	noProperty, otherValues, public := missing(), missing(), repotest.Empty()
	noProperty.GateValues, otherValues.GateValues, public.Visibility = nil, []string{"owner"}, "public"
	for want, repo := range map[string]*repotest.Repo{
		"already exists and has commits: set it up with `chuck repo add acme/app`":          repotest.New(),
		"no merge-gate property that can be \"chuck\": run `chuck repo org-setup`":          noProperty,
		"acme has no merge-gate property that can be \"chuck\": run `chuck repo org-setup`": otherValues,
		"already exists, empty, and is public, not private":                                 public,
	} {
		r := repoNew(t, repo, "--stack", "go")
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, want) {
			t.Errorf("exit %d, want %q: %s%s", r.code, want, r.stdout, r.stderr)
		}
	}
}

// An empty repo of that name, as a creation that stopped part way leaves.
func TestRepoNewOnAnEmptyRepo(t *testing.T) {
	repo := repotest.Empty()
	repo.Labels["priority:p0"], repo.AutoMerge, repo.Gate = 41, true, "owner"
	r := repoNew(t, repo, "--stack", "go", "--builder", "tinker")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	r.wants(t, "\nRepo: already there, private, with no commits\n", "\nAllow auto-merge: already on\n", "\nmerge-gate: owner -> chuck\n")
	if strings.Contains(r.stdout, "  priority:p0\n") || r.loop(t).Labels["priority:p0"] != 41 {
		t.Errorf("a label there already is made again, or not pinned:\n%s", r.stdout)
	}
}

// newApply runs `chuck repo new --apply` with args on acme/app, signed in as
// ann, and fails unless the sign-in was revoked last.
func newApply(t *testing.T, repo *repotest.Repo, args ...string) addRun {
	t.Helper()
	if repo.GitDir == "" {
		repo.GitDir = t.TempDir()
	}
	var out addRun
	srv := setupServer(t, repo, "ann", &out.calls)
	var stdout, stderr strings.Builder
	out.code = repoAt(srv.URL, append(append([]string{"new", "--apply", "--stack", "go"}, args...), "acme/app"), &stdout, &stderr)
	out.stdout, out.stderr = stdout.String(), stderr.String()
	revokedLast(t, out.calls)
	return out
}

// created fails unless repo is acme/app as r's plan showed it, its main one
// commit by ann, with the ids of its labels in loop.json.
func (r addRun) created(t *testing.T, repo *repotest.Repo, gate string, labels ...string) {
	t.Helper()
	if !repo.AutoMerge || repo.Gate != gate || len(repo.Pulls) != 0 || len(repo.Refs) != 1 {
		t.Errorf("auto-merge %v, gate %q, pulls %q, refs %v", repo.AutoMerge, repo.Gate, repo.Pulls, repo.Refs)
	}
	c := repo.Commits[repo.Refs["main"]]
	if len(repo.Commits) != 1 || len(c.Parents) != 0 || c.Author != "ann <5+ann@users.noreply.github.com>" || c.Message != "Set up chuck" {
		t.Errorf("commits %+v", repo.Commits)
	}
	files := repo.Files("main")
	for _, p := range []string{preset.CIFile, preset.CodeownersFile, preset.SkillsLock, preset.AgentsFile, preset.ClaudeFile, preset.ProfileFile} {
		if files[p] != r.planned(t, p) {
			t.Errorf("%s is not as planned:\n%s", p, files[p])
		}
	}
	_, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range skills {
		if files[s.Path] != string(s.Data) {
			t.Errorf("%s is not chuck's", s.Path)
		}
	}
	if want := len(skills) + 6; len(files) != want {
		t.Errorf("%d files, want %d", len(files), want)
	}
	shown, got := r.loop(t), loopOf(t, files)
	if len(got.Labels) != len(labels) {
		t.Errorf("loop.json pins %v", got.Labels)
	}
	for _, l := range labels {
		if got.Labels[l] == 0 || got.Labels[l] != repo.Labels[l] {
			t.Errorf("loop.json pins %s as %d, GitHub's id is %d", l, got.Labels[l], repo.Labels[l])
		}
	}
	shown.Labels, got.Labels = nil, nil
	a, _ := json.Marshal(shown)
	if b, _ := json.Marshal(got); string(a) != string(b) {
		t.Errorf("loop.json %s, planned %s", b, a)
	}
}

var pinned = []string{"builder:tinker", "priority:p0", "priority:p1", "priority:p2", "priority:p3"}

func TestRepoNewApply(t *testing.T) {
	plan := repoNew(t, missing(), "--stack", "go", "--builder", "tinker").stdout
	plan, _, _ = strings.Cut(plan, "Nothing was changed.")

	repo := missing()
	// A label the org gives every new repo.
	repo.Labels["priority:p1"] = 9
	r := newApply(t, repo, "--builder", "tinker")
	r.created(t, repo, "chuck", pinned...)
	if repo.Visibility != "private" || repo.Labels["priority:p1"] != 9 || repo.Labels["loop:ready"] == 0 {
		t.Errorf("%s, labels %v", repo.Visibility, repo.Labels)
	}
	steps := "  done     Create the repo, private\n  done     Set merge-gate to owner\n  done     Make 24 labels\n" +
		"  done     Turn on Allow auto-merge\n  done     Push the seed commit to main\n  done     Set merge-gate to chuck\n" +
		"The repo: https://github.com/acme/app\n\nCHECK "
	if !strings.HasPrefix(r.stdout, plan+steps) {
		t.Errorf("output:\n%s\n%s", r.stdout, r.stderr)
	}
	// The fake has no rulesets, so doctor misses.
	if r.code != 1 || !regexp.MustCompile(`doctor has \d+ misses\n$`).MatchString(r.stderr) || !strings.HasSuffix(r.stdout, " to review\n") {
		t.Errorf("exit %d: %s", r.code, r.stderr)
	}
	var order []string
	for _, w := range repo.Writes {
		if len(order) == 0 || order[len(order)-1] != w {
			order = append(order, w)
		}
	}
	if want := []string{"ann POST /orgs/acme/repos", "ann PATCH /properties/values", "ann POST /labels", "ann PATCH ", "ann push", "ann PATCH /properties/values"}; !slices.Equal(order, want) {
		t.Errorf("writes in order %q, want %q", order, want)
	}

	// Running it again changes nothing, now that there is a commit.
	repo.Writes = nil
	if r = newApply(t, repo, "--builder", "tinker"); r.code != 1 || len(repo.Writes) != 0 || !strings.Contains(r.stderr, "chuck repo add acme/app") {
		t.Errorf("exit %d, writes %q: %s", r.code, repo.Writes, r.stderr)
	}
}

// Where the org is set up, doctor has nothing to say.
func TestRepoNewApplyNoMiss(t *testing.T) {
	repo := missing()
	ruleset := func(id int, target, include, exclude, rules string) string {
		return fmt.Sprintf(`{"id":%d,"name":"r%d","target":%q,"enforcement":"active","bypass_actors":[],
			"conditions":{"ref_name":{"include":[%q],"exclude":[%s]}},"rules":[%s]}`, id, id, target, include, exclude, rules)
	}
	repo.Static = map[string]string{
		"/repos/acme/app/rulesets?includes_parents=true&per_page=100": `[{"id":1},{"id":2},{"id":3}]`,
		"/repos/acme/app/rulesets/1?includes_parents=true": ruleset(1, "branch", "~DEFAULT_BRANCH", "",
			`{"type":"deletion"},{"type":"non_fast_forward"},
			{"type":"pull_request","parameters":{"required_approving_review_count":0,"dismiss_stale_reviews_on_push":true,"require_code_owner_review":true}},
			{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"ci","integration_id":15368},{"context":"chuck/loop","integration_id":77}]}}`),
		"/repos/acme/app/rulesets/2?includes_parents=true": ruleset(2, "branch", "~ALL", `"~DEFAULT_BRANCH"`, `{"type":"creation"},{"type":"update"}`),
		"/repos/acme/app/rulesets/3?includes_parents=true": ruleset(3, "tag", "~ALL", "", `{"type":"creation"},{"type":"update"},{"type":"deletion"}`),
		"/repos/acme/app/codeowners/errors?ref=main":       `{"errors":[]}`,
		"/repos/acme/app/actions/secrets":                  `{"total_count":0}`,
		"/repos/acme/app/actions/organization-secrets":     `{"total_count":0}`,
		"/repos/acme/app/environments?per_page=100":        `{"environments":[]}`,
		"/repos/acme/app/actions/permissions/workflow":     `{"default_workflow_permissions":"read"}`,
	}
	r := newApply(t, repo, "--public", "--chuck-app-id", "77")
	r.created(t, repo, "chuck")
	if r.code != 0 || repo.Visibility != "public" || !strings.Contains(r.stdout, "acme/app: 0 miss") {
		t.Errorf("exit %d, %s:\n%s\n%s", r.code, repo.Visibility, r.stdout[max(0, len(r.stdout)-3000):], r.stderr)
	}
}

func TestRepoNewApplyOwnerGate(t *testing.T) {
	repo := missing()
	r := newApply(t, repo, "--gate", "owner")
	r.created(t, repo, "owner")
	if strings.Count(r.stdout, "Set merge-gate to") != 1 {
		t.Errorf("output:\n%s", r.stdout)
	}
}

// A step GitHub refuses is named, and the same command then does the rest.
func TestRepoNewApplyAgainAfterAFailure(t *testing.T) {
	for refused, step := range map[string]string{
		"POST /orgs/acme/repos":    "Create the repo, private",
		"PATCH /properties/values": "Set merge-gate to owner",
		"POST /labels":             "Make 24 labels",
		"PATCH ":                   "Turn on Allow auto-merge",
	} {
		t.Run(step, func(t *testing.T) {
			repo := missing()
			repo.Fail[refused] = http.StatusForbidden
			r := newApply(t, repo, "--builder", "tinker")
			if r.code != 1 || len(repo.Commits) != 0 || !strings.Contains(r.stdout, "  failed   "+step+"\n") ||
				!strings.Contains(r.stdout, "  not run  Push the seed commit to main\n") ||
				!strings.Contains(r.stderr, "chuck repo new: "+step+": ") || !strings.Contains(r.stderr, "refused by the fake") ||
				!strings.Contains(r.stderr, "What is marked done was made. Run the same command again") {
				t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
			}
			delete(repo.Fail, refused)
			newApply(t, repo, "--builder", "tinker").created(t, repo, "chuck", pinned...)
		})
	}
}

// An empty repo already at chuck's gate is held to the owner's for the push,
// and a refused push names the rules that refused it.
func TestRepoNewApplySeedRefused(t *testing.T) {
	repo := repotest.Empty()
	repo.Gate = "chuck"
	newApply(t, repo).created(t, repo, "chuck")

	// A repo whose gate the property does not move.
	repo = repotest.Empty()
	repo.StuckGate = "chuck"
	r := newApply(t, repo)
	if r.code != 1 || len(repo.Commits) != 0 || !strings.Contains(r.stdout, "  not run  Set merge-gate to chuck\n") ||
		!strings.Contains(r.stderr, "Push the seed commit to main: GitHub refused the push: pre-receive hook declined\n"+
			"error: GH013: Repository rule violations found for refs/heads/main.\n- 2 of 2 required status checks are expected.\nWhat is marked done") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
}

// Once the seed is in, chuck repo add is what finishes.
func TestRepoNewApplyFailsAfterTheSeed(t *testing.T) {
	repo := missing()
	repo.FailGate = "chuck"
	r := newApply(t, repo, "--builder", "tinker")
	if r.code != 1 || repo.Gate != "owner" || len(repo.Commits) != 1 ||
		!strings.Contains(r.stderr, "Set merge-gate to chuck: ") || !strings.Contains(r.stderr, "chuck repo add --apply with the same settings does only what is left") {
		t.Fatalf("exit %d, gate %q: %s", r.code, repo.Gate, r.stderr)
	}
	repo.FailGate = ""
	if r = cliApply(t, repo, "ann", "--stack", "go", "--builder", "tinker"); r.code != 0 || repo.Gate != "chuck" || len(repo.Pulls) != 0 || len(repo.Commits) != 1 {
		t.Errorf("exit %d, gate %q, pulls %q: %s", r.code, repo.Gate, repo.Pulls, r.stderr)
	}
}

// The gates hold the default branch, so it must be the one with the seed.
func TestRepoNewApplyDefaultBranch(t *testing.T) {
	repo := missing()
	repo.DefaultBranch = "master"
	newApply(t, repo).created(t, repo, "chuck")
	if repo.DefaultBranch != "main" {
		t.Errorf("default branch %s", repo.DefaultBranch)
	}
}

func TestRepoNewRenamedRepo(t *testing.T) {
	var calls []string
	srv := setupServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app" {
			w.Header().Set("Location", "/repositories/1")
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		repotest.Empty().ServeHTTP(w, r)
	}), "ann", &calls)
	var stdout, stderr strings.Builder
	if code := repoAt(srv.URL, []string{"new", "--stack", "go", "acme/app"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "renamed or moved from there: choose another name") {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
}
