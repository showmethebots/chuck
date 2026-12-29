package main

import (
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
	r.wants(t, "`chuck repo new` wrote", "`acme/app`, private.")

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
		"--stack: Choose node, go or static":      nil,
		"--stack: Choose node, go or static: a":   {"--stack", "rust"},
		`no builder named "nobody"`:               {"--stack", "go", "--builder", "nobody"},
		"--deploy: Creating a repo does not supp": {"--stack", "go", "--deploy"},
		"--apply is not built yet":                {"--stack", "go", "--apply"},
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
