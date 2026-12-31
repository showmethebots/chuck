package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/setupapp"
	"github.com/showmethebots/chuck/internal/setupapp/repotest"
)

// cliApply runs `chuck repo add --apply` with args against repo, signed in
// with token, and fails unless the sign-in was revoked last.
func cliApply(t *testing.T, repo *repotest.Repo, token string, args ...string) addRun {
	t.Helper()
	var out addRun
	srv := setupServer(t, repo, token, &out.calls)
	var stdout, stderr strings.Builder
	out.code = applyAt(srv.URL, args, &stdout, &stderr)
	out.stdout, out.stderr = stdout.String(), stderr.String()
	revokedLast(t, out.calls)
	return out
}

func revokedLast(t *testing.T, calls []string) {
	t.Helper()
	if n := len(calls); n == 0 || calls[n-1] != "DELETE /applications/id/token" {
		t.Errorf("the sign-in was not revoked last: %q", calls)
	}
}

// setupServer is GitHub with repo on it, signing anyone in with token. It
// adds each request to calls.
func setupServer(t *testing.T, repo http.Handler, token string, calls *[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*calls = append(*calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/login/device/code":
			_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "d", "user_code": "AB-CD", "verification_uri": "https://github.com/login/device", "expires_in": 900, "interval": 1})
		case "/login/oauth/access_token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token})
		case "/applications/id/token":
			w.WriteHeader(http.StatusNoContent)
		default:
			repo.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// applyAt runs chuck repo add --apply on acme/app against the GitHub at url.
func applyAt(url string, args []string, stdout, stderr io.Writer) int {
	return repoAt(url, append(append([]string{"add", "--apply"}, args...), "acme/app"), stdout, stderr)
}

// repoAt runs chuck repo with args against the GitHub at url.
func repoAt(url string, args []string, stdout, stderr io.Writer) int {
	old := newSetupApp
	defer func() { newSetupApp = old }()
	newSetupApp = func(c config.SetupApp) *setupapp.App {
		return &setupapp.App{ClientID: c.ClientID, ClientSecret: c.ClientSecret, GitHubURL: url, APIURL: url,
			Sleep: func(context.Context, time.Duration) error { return nil }}
	}
	env := map[string]string{"CHUCK_SETUP_CLIENT_ID": "id", "CHUCK_SETUP_CLIENT_SECRET": "s"}
	return runRepo(context.Background(), args,
		func(k string) string { return env[k] }, "../../config", stdout, stderr)
}

const setupPR = "https://github.com/acme/app/pull/1"

func TestRepoAddApply(t *testing.T) {
	repo := repotest.New()
	repo.Labels["priority:p1"] = 7
	main := maps.Clone(repo.Files("main"))
	r := cliApply(t, repo, "ann", "--builder", "tinker")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}

	// The labels, the one there already left as it was.
	for _, l := range []string{"builder:tinker", "priority:p0", "priority:p2", "priority:p3", "loop:ready", "loop:done"} {
		if repo.Labels[l] == 0 {
			t.Errorf("label %s was not made", l)
		}
	}
	if repo.Labels["priority:p1"] != 7 || repo.Labels["bug"] != 1 {
		t.Errorf("a label there already changed: %v", repo.Labels)
	}
	if !repo.AutoMerge || repo.Gate != "chuck" {
		t.Errorf("auto-merge %v, gate %q", repo.AutoMerge, repo.Gate)
	}

	// One pull request, everything written as the person signed in, in order.
	if !slices.Equal(repo.Pulls, []string{setupPR}) || !maps.Equal(repo.Files("main"), main) {
		t.Errorf("pulls %q, main %v", repo.Pulls, repo.Files("main"))
	}
	var order []string
	for _, w := range repo.Writes {
		what, ok := strings.CutPrefix(w, "ann ")
		if !ok {
			t.Errorf("a write as someone else: %q", w)
		}
		if len(order) == 0 || order[len(order)-1] != what {
			order = append(order, what)
		}
	}
	want := []string{"POST /labels", "PATCH ", "PATCH /properties/values", "POST /git/trees", "POST /git/commits", "POST /git/refs", "POST /pulls"}
	if !slices.Equal(order, want) {
		t.Errorf("writes in order %q, want %q", order, want)
	}

	// The files are the ones the plan printed, but for the label ids.
	files := repo.Files("chuck-setup")
	for _, p := range []string{".github/CODEOWNERS", ".github/workflows/ci.yml", ".claude/skills.json", "AGENTS.md"} {
		if files[p] != r.planned(t, p) {
			t.Errorf("%s is not as planned:\n%s", p, files[p])
		}
	}
	shown, got := r.loop(t), loopOf(t, files)
	for _, l := range []string{"builder:tinker", "priority:p0", "priority:p1", "priority:p2", "priority:p3"} {
		if got.Labels[l] != repo.Labels[l] {
			t.Errorf("loop.json pins %s as %d, GitHub's id is %d", l, got.Labels[l], repo.Labels[l])
		}
	}
	shown.Labels, got.Labels = nil, nil
	a, _ := json.Marshal(shown)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Errorf("loop.json %s, planned %s", b, a)
	}

	// Doctor's table comes first; the link and what is left come last.
	if !strings.HasPrefix(r.stdout, "Before:\nCHECK") ||
		!strings.HasSuffix(r.stdout, "\nSetup pull request: "+setupPR+"\nMerging it is the step left.\n") {
		t.Errorf("output:\n%s", r.stdout)
	}
	for _, want := range []string{"done     Make ", "done     Turn on Allow auto-merge\n", "done     Set merge-gate to chuck\n", "done     Open the setup pull request\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("no %q in:\n%s", want, r.stdout)
		}
	}
}

// loopOf is loop.json among files, as `chuck validate` accepts it.
func loopOf(t *testing.T, files map[string]string) *config.Loop {
	t.Helper()
	name := filepath.Join(t.TempDir(), "loop.json")
	if err := os.WriteFile(name, []byte(files[config.LoopFile]), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code := runValidate("../../config", []string{name}, &out, &out); code != 0 {
		t.Fatalf("chuck validate: exit %d: %s", code, out.String())
	}
	l, err := config.ParseLoop([]byte(files[config.LoopFile]))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestRepoAddApplyOwnerGate(t *testing.T) {
	repo := repotest.New()
	if r := cliApply(t, repo, "ann", "--gate", "owner"); r.code != 0 || repo.Gate != "owner" || !repo.AutoMerge {
		t.Errorf("exit %d, gate %q, auto-merge %v: %s", r.code, repo.Gate, repo.AutoMerge, r.stderr)
	}
}

func TestRepoAddApplyAgain(t *testing.T) {
	repo := repotest.New()
	if r := cliApply(t, repo, "ann", "--builder", "tinker"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}

	// While the pull request is open: nothing moves, and the link is to it.
	labels, refs := maps.Clone(repo.Labels), maps.Clone(repo.Refs)
	r := cliApply(t, repo, "ann", "--builder", "tinker")
	if r.code != 0 || !strings.HasSuffix(r.stdout, "\nNothing was changed: the setup pull request is already open.\n"+
		"Setup pull request: "+setupPR+"\nMerging it is the step left.\n") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
	if !maps.Equal(repo.Labels, labels) || !maps.Equal(repo.Refs, refs) || len(repo.Pulls) != 1 {
		t.Errorf("labels %v, refs %v, pulls %q", repo.Labels, repo.Refs, repo.Pulls)
	}

	// Once it merges: nothing to change, and doctor's table of the repo now.
	repo.Merge("chuck-setup")
	repo.Writes = nil
	r = cliApply(t, repo, "ann", "--builder", "tinker")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "Now:\nCHECK") || !strings.Contains(r.stdout, "acme/app: ") ||
		!strings.HasSuffix(r.stdout, "\nNothing to change: the repo is already set up with these settings.\n") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
	if len(repo.Writes) != 0 || len(repo.Pulls) != 0 {
		t.Errorf("writes %q, pulls %q", repo.Writes, repo.Pulls)
	}
}

// A commit someone added to the open pull request is never undone.
func TestRepoAddApplyKeepsACommitOnThePR(t *testing.T) {
	repo := repotest.New()
	cliApply(t, repo, "ann")
	files := maps.Clone(repo.Files("chuck-setup"))
	files[".github/workflows/ci.yml"] += "# fixed\n"
	repo.Push("chuck-setup", files)
	head := repo.Refs["chuck-setup"]

	r := cliApply(t, repo, "ann")
	if r.code != 1 || !strings.Contains(r.stderr, "has a commit no setup made") ||
		!strings.HasSuffix(r.stdout, "\nSetup pull request: "+setupPR+"\n") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
	if repo.Refs["chuck-setup"] != head || len(repo.Pulls) != 1 {
		t.Errorf("the branch moved, or another pull request: %q", repo.Pulls)
	}
}

// Once the default branch moves, the open pull request is brought up to date.
func TestRepoAddApplyUpdatesTheOpenPR(t *testing.T) {
	repo := repotest.New()
	cliApply(t, repo, "ann")
	main := maps.Clone(repo.Files("main"))
	main["new.txt"] = "new\n"
	repo.Push("main", main)
	r := cliApply(t, repo, "ann")
	if r.code != 0 || !strings.Contains(r.stdout, "\nThe setup pull request was open already: its branch now holds") ||
		!strings.HasSuffix(r.stdout, setupPR+"\nMerging it is the step left.\n") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
	if repo.Files("chuck-setup")["new.txt"] == "" || len(repo.Pulls) != 1 {
		t.Errorf("not updated, or another pull request: %q", repo.Pulls)
	}
}

// With its output a closed pipe, as in | head, the command must live to
// revoke the sign-in, and must not apply a plan nobody saw. The process
// matters: Go ends one that writes to a closed standard output.
func TestRepoAddApplyClosedOutput(t *testing.T) {
	if url := os.Getenv("CHUCK_TEST_SETUP_URL"); url != "" {
		os.Exit(applyAt(url, nil, os.Stdout, os.Stderr))
	}
	repo := repotest.New()
	var calls []string
	srv := setupServer(t, repo, "ann", &calls)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer func() { _ = w.Close() }()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRepoAddApplyClosedOutput$")
	cmd.Env = append(os.Environ(), "CHUCK_TEST_SETUP_URL="+srv.URL)
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "the output was cut off") {
		t.Errorf("%v: %s", err, stderr.String())
	}
	srv.Close()
	revokedLast(t, calls)
	if len(repo.Writes) != 0 {
		t.Errorf("applied a plan nobody saw: %q", repo.Writes)
	}
}

// Closing the terminal stops the command, and still revokes the sign-in.
func TestRepoAddApplyHangup(t *testing.T) {
	if url := os.Getenv("CHUCK_TEST_HANGUP_URL"); url != "" {
		os.Exit(applyAt(url, nil, os.Stdout, os.Stderr))
	}
	reached := make(chan struct{})
	var once sync.Once
	var calls []string
	// GitHub answers no read, so the hangup finds the command waiting.
	srv := setupServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(reached) })
		<-r.Context().Done()
	}), "ann", &calls)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRepoAddApplyHangup$")
	cmd.Env = append(os.Environ(), "CHUCK_TEST_HANGUP_URL="+srv.URL)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	<-reached
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("%v", err)
	}
	srv.Close()
	revokedLast(t, calls)
}

// A setup pull request someone closed is opened again from the same branch.
func TestRepoAddApplyReopensAClosedPR(t *testing.T) {
	repo := repotest.New()
	cliApply(t, repo, "ann")
	repo.Pulls = nil
	r := cliApply(t, repo, "ann")
	if r.code != 0 || !strings.HasSuffix(r.stdout, "pull/2\nMerging it is the step left.\n") || strings.Contains(r.stdout, "Nothing was changed") {
		t.Errorf("exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
}

func TestRepoAddApplyRefused(t *testing.T) {
	names := []string{"Make 24 labels", "Turn on Allow auto-merge", "Set merge-gate to chuck", "Open the setup pull request"}
	for i, refused := range []string{"POST /labels", "PATCH ", "PATCH /properties/values", "POST /pulls"} {
		t.Run(names[i], func(t *testing.T) {
			repo := repotest.New()
			repo.Fail[refused] = http.StatusForbidden
			r := cliApply(t, repo, "ann", "--builder", "tinker")
			if r.code != 1 || len(repo.Pulls) != 0 {
				t.Errorf("exit %d, pulls %q", r.code, repo.Pulls)
			}
			if !strings.Contains(r.stderr, names[i]+": ") || !strings.Contains(r.stderr, "refused by the fake") {
				t.Errorf("the refused step is not named: %s", r.stderr)
			}
			for j, n := range names {
				state := "done     "
				if j == i {
					state = "failed   "
				} else if j > i {
					state = "not run  "
				}
				if !strings.Contains(r.stdout, "\n  "+state+n+"\n") {
					t.Errorf("%s is not %q in:\n%s", n, state, r.stdout)
				}
			}
			if got := []bool{repo.Labels["loop:ready"] != 0, repo.AutoMerge, repo.Gate != ""}; got[0] != (i > 0) || got[1] != (i > 1) || got[2] != (i > 2) {
				t.Errorf("labels, auto-merge, gate changed: %v", got)
			}
			if last := repo.Writes[len(repo.Writes)-1]; last != "ann "+refused {
				t.Errorf("a write after the refused one: %q", last)
			}

			// Someone who may do it runs it again, which finishes it.
			delete(repo.Fail, refused)
			r = cliApply(t, repo, "bob", "--builder", "tinker")
			if r.code != 0 || !slices.Equal(repo.Pulls, []string{setupPR}) || !repo.AutoMerge || repo.Gate != "chuck" ||
				loopOf(t, repo.Files("chuck-setup")).Labels["builder:tinker"] != repo.Labels["builder:tinker"] {
				t.Errorf("exit %d, pulls %q, auto-merge %v, gate %q: %s", r.code, repo.Pulls, repo.AutoMerge, repo.Gate, r.stderr)
			}
			if last := repo.Writes[len(repo.Writes)-1]; last != "bob POST /pulls" {
				t.Errorf("last write %q", last)
			}
		})
	}
}
