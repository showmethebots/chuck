package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/memory"
)

// TestChuckWorkerBinaryAgainstTheRunAPI builds cmd/chuck-worker and runs it
// as a Machine would, against this package's real run API, with a fake
// claude on PATH and the repo served from a local bare clone. It checks
// the two halves agree on the spec, token and verdict wire formats.
func TestChuckWorkerBinaryAgainstTheRunAPI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "chuck-worker")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/chuck-worker").CombinedOutput(); err != nil {
		t.Fatalf("build chuck-worker: %v\n%s", err, out)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t.invalid"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	base := filepath.Join(tmp, "origin")
	bare := filepath.Join(base, "showmethebots", "demos.git")
	git(tmp, "init", "-q", "--bare", "-b", "main", bare)
	seed := filepath.Join(tmp, "seed")
	git(tmp, "clone", "-q", bare, seed)
	if err := os.WriteFile(filepath.Join(seed, "README"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", "README")
	git(seed, "commit", "-q", "-m", "seed")
	git(seed, "push", "-q", "origin", "HEAD:main")

	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	// Point github.com at the local origin.
	gitconfig := "[url \"file://" + base + "/\"]\n\tinsteadOf = https://github.com/\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	bindir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bindir, 0o755); err != nil {
		t.Fatal(err)
	}
	result := `{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":3,"output_tokens":2},` +
		`"structured_output":{"outcome":"ready_for_approval","summary":"ok","criteria_ids":["AC-1"],"sub_issues":[],"supersedes":[],"questions":[]}}`
	claude := "#!/bin/sh\ncat > /dev/null\ntest -f README || exit 9\necho '" + result + "'\n"
	if err := os.WriteFile(filepath.Join(bindir, "claude"), []byte(claude), 0o755); err != nil {
		t.Fatal(err)
	}

	fx := newFixture(t)
	// The worker keeps its own deadline on the real clock.
	fx.now = time.Now()
	run, mc := fx.launch(fx.item(memory.KindIssue, 12, "intake"), config.StageIntake)
	cmd := exec.Command(bin)
	cmd.Env = []string{"PATH=" + bindir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + home,
		EnvURL + "=" + fx.srv.URL, EnvRunID + "=" + mc.Env[EnvRunID], EnvToken + "=" + mc.Env[EnvToken]}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chuck-worker: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "verdict posted") {
		t.Errorf("output:\n%s", out)
	}
	got := fx.run(run.ID)
	if got.Status != memory.RunFinished || !strings.Contains(got.VerdictJSON, "ready_for_approval") {
		t.Fatalf("run %+v", got)
	}
	if len(fx.tokens.calls) == 0 {
		t.Error("the worker never fetched a GitHub token")
	}
}
