package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/worker"
)

const runToken = "run-token-abcdefghijklmnopqrstuvwxyz0123456789"

// fakeChuck is the run API: it serves a spec, mints numbered tokens and
// records verdicts.
type fakeChuck struct {
	t        *testing.T
	srv      *httptest.Server
	spec     worker.Spec
	tokens   atomic.Int32
	failPost atomic.Int32 // answer this many verdict posts with 503 first
	postCode int          // then this (0: 200)

	mu       sync.Mutex
	posts    int
	verdict  *worker.VerdictPost
	evidence []byte
}

func newFakeChuck(t *testing.T, spec worker.Spec) *fakeChuck {
	f := &fakeChuck{t: t, spec: spec}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+runToken || r.PathValue("id") != "7" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /api/runs/{id}/spec", auth(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(f.spec)
	}))
	mux.HandleFunc("GET /api/runs/{id}/token", auth(func(w http.ResponseWriter, _ *http.Request) {
		n := f.tokens.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_token%d", n), "expires_at": time.Now().Add(time.Hour)})
	}))
	mux.HandleFunc("POST /api/runs/{id}/verdict", auth(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.posts++
		if f.failPost.Load() > 0 {
			f.failPost.Add(-1)
			http.Error(w, "deploying", http.StatusServiceUnavailable)
			return
		}
		mr, err := r.MultipartReader()
		if err != nil {
			t.Errorf("verdict is not multipart: %v", err)
			return
		}
		part, err := mr.NextPart()
		if err != nil || part.FormName() != "verdict" {
			t.Errorf("first part: %v %v", part, err)
			return
		}
		var v worker.VerdictPost
		dec := json.NewDecoder(part)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			t.Errorf("verdict part: %v", err)
		}
		f.verdict = &v
		if part, err = mr.NextPart(); err == nil {
			if part.FormName() != "evidence" {
				t.Errorf("second part %q", part.FormName())
			}
			f.evidence, _ = io.ReadAll(part)
		}
		if f.postCode != 0 {
			w.WriteHeader(f.postCode)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeChuck) posted() (*worker.VerdictPost, []byte, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.verdict, f.evidence, f.posts
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t.invalid"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// origin makes a bare repo at base/acme/shop.git with one commit on main.
func origin(t *testing.T) string {
	base := t.TempDir()
	bare := filepath.Join(base, "acme", "shop.git")
	gitT(t, base, "init", "-q", "--bare", "-b", "main", bare)
	seed := t.TempDir()
	gitT(t, seed, "clone", "-q", bare, ".")
	if err := os.WriteFile(filepath.Join(seed, "README"), []byte("shop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, seed, "add", "README")
	gitT(t, seed, "commit", "-q", "-m", "seed")
	gitT(t, seed, "push", "-q", "origin", "HEAD:main")
	return base + string(filepath.Separator)
}

// fakeClaude writes a claude stand-in that records its args, stdin and
// environment under $HOME, then runs body.
func fakeClaude(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/claude.args\"\ncat > \"$HOME/claude.prompt\"\nenv > \"$HOME/claude.env\"\n" + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func baseSpec(stage string) worker.Spec {
	s := worker.Spec{
		RunID: 7, Repo: "acme/shop", Stage: stage, Attempt: 1, Issue: 12,
		Ref: "main", Base: "main", Prompt: "do the thing", Schema: json.RawMessage(`{"type":"object"}`),
		Model: "claude-sonnet-5-5", MaxTurns: 40, Deadline: time.Now().Add(time.Hour),
	}
	switch stage {
	case "build":
		s.Ref, s.Push = "chuck/issue-12", "chuck/issue-12"
	case "validate":
		s.PR, s.DevURL, s.Env = 30, "https://dev.example.com", map[string]string{"TEST_USER": "demo", "CHUCK_RUN_TOKEN": "x", "PATH": "/evil"}
	}
	return s
}

func newTestRunner(t *testing.T, f *fakeChuck, cloneBase, claude string) (*runner, string) {
	f.spec.Anthropic = f.srv.URL + "/api/runs/7/anthropic/"
	home := t.TempDir()
	w := newWorker(f.srv.URL+"/", 7, runToken, home, os.Getenv("PATH"), io.Discard)
	w.claude, w.cloneBase, w.browsers = claude, cloneBase, "/ms-playwright"
	w.retryFirst, w.retryFor, w.killAfter = 10*time.Millisecond, 5*time.Second, 2*time.Second
	return w, home
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const okResult = `{"type":"result","subtype":"success","is_error":false,"structured_output":{"outcome":"done"},"usage":{"input_tokens":10,"output_tokens":5}}`

func TestBuildPostsStructuredOutput(t *testing.T) {
	f := newFakeChuck(t, baseSpec("build"))
	w, home := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, ev, _ := f.posted()
	if v == nil || string(v.StructuredOutput) != `{"outcome":"done"}` || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	if v.ExitCode == nil || *v.ExitCode != 0 || !strings.Contains(string(v.Usage), `"output_tokens":5`) {
		t.Errorf("exit %v usage %s", v.ExitCode, v.Usage)
	}
	if !strings.Contains(v.LogTail, "verdict") && !strings.Contains(v.LogTail, okResult) {
		t.Errorf("log tail %q lacks claude's output", v.LogTail)
	}
	if ev != nil {
		t.Error("build posted evidence")
	}
	args := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(home, "claude.args"))), "\n")
	for _, want := range [][2]string{{"--json-schema", `{"type":"object"}`}, {"--model", "claude-sonnet-5-5"}, {"--max-turns", "40"}, {"--output-format", "json"}} {
		i := slices.Index(args, want[0])
		if i < 0 || i+1 >= len(args) || args[i+1] != want[1] {
			t.Errorf("args %q lack %s %s", args, want[0], want[1])
		}
	}
	if args[0] != "-p" || !slices.Contains(args, "--dangerously-skip-permissions") || slices.Contains(args, "--allowedTools") {
		t.Errorf("build args %q", args)
	}
	if p := readFile(t, filepath.Join(home, "claude.prompt")); p != "do the thing" {
		t.Errorf("prompt on stdin %q", p)
	}
	env := readFile(t, filepath.Join(home, "claude.env"))
	if !strings.Contains(env, "ANTHROPIC_API_KEY="+runToken+"\n") ||
		!strings.Contains(env, "ANTHROPIC_BASE_URL="+f.srv.URL+"/api/runs/7/anthropic\n") {
		t.Errorf("claude env lacks the proxy:\n%s", env)
	}
	if strings.Contains(env, "CHUCK_") || strings.Contains(env, "ghs_token") {
		t.Errorf("claude env carries chuck's variables or the GitHub token:\n%s", env)
	}
	// A build branch that does not exist yet starts from main.
	if br := gitT(t, filepath.Join(home, "work", "repo"), "branch", "--show-current"); br != "chuck/issue-12" {
		t.Errorf("branch %q", br)
	}
	ex := readFile(t, filepath.Join(home, "work", "repo", ".git", "info", "exclude"))
	for _, want := range []string{"/evidence/", "git-credentials", "hosts.yml"} {
		if !strings.Contains(ex, want) {
			t.Errorf("exclude lacks %s:\n%s", want, ex)
		}
	}
}

func TestTokenRefresh(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	w, home := newTestRunner(t, f, origin(t), fakeClaude(t, "sleep 1\necho '"+okResult+"'"))
	w.refresh = 100 * time.Millisecond
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := f.tokens.Load()
	if n < 3 {
		t.Fatalf("token minted %d times; want a first mint and refreshes", n)
	}
	creds := readFile(t, w.credsFile())
	hosts := readFile(t, w.ghHosts())
	// The files hold a refreshed token, not the first one.
	if strings.Contains(creds, "ghs_token1@") || !strings.HasPrefix(creds, "https://x-access-token:ghs_token") {
		t.Errorf("credentials %q", creds)
	}
	if !strings.Contains(hosts, "oauth_token: ghs_token") || strings.Contains(hosts, "ghs_token1\n") {
		t.Errorf("gh hosts %q", hosts)
	}
	for _, p := range []string{w.credsFile(), w.ghHosts()} {
		if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", p, st.Mode())
		}
	}
	if cfg := readFile(t, filepath.Join(home, ".gitconfig")); !strings.Contains(cfg, "store --file="+w.credsFile()) {
		t.Errorf("git credential helper not set:\n%s", cfg)
	}
}

func TestDeadlinePushesAndPostsTimeout(t *testing.T) {
	spec := baseSpec("build")
	f := newFakeChuck(t, spec)
	base := origin(t)
	w, _ := newTestRunner(t, f, base, fakeClaude(t, `echo wip > feature.txt
trap 'echo got TERM; exit 143' TERM
sleep 60 & wait`))
	f.spec.Deadline = time.Now().Add(w.grace + 500*time.Millisecond)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || v.Error != "timeout" || (v.StructuredOutput != nil && string(v.StructuredOutput) != "null") {
		t.Fatalf("verdict %+v; want error timeout", v)
	}
	if !strings.Contains(v.LogTail, "got TERM") {
		t.Errorf("claude was not sent SIGTERM; log:\n%s", v.LogTail)
	}
	got := gitT(t, filepath.Join(base, "acme", "shop.git"), "show", "chuck/issue-12:feature.txt")
	if got != "wip" {
		t.Errorf("pushed feature.txt = %q", got)
	}
}

func TestReviewTimeoutDoesNotPush(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	base := origin(t)
	w, _ := newTestRunner(t, f, base, fakeClaude(t, "echo x > stray.txt\nexec sleep 60"))
	f.spec.Deadline = time.Now().Add(w.grace + 300*time.Millisecond)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := f.posted(); v == nil || v.Error != "timeout" {
		t.Fatalf("verdict %+v", v)
	}
	if n := gitT(t, filepath.Join(base, "acme", "shop.git"), "rev-list", "--count", "--all"); n != "1" {
		t.Errorf("review pushed: %s commits", n)
	}
}

func TestValidateEvidenceTar(t *testing.T) {
	f := newFakeChuck(t, baseSpec("validate"))
	base := origin(t)
	// Validate checks out the deployed commit by sha.
	f.spec.Ref = gitT(t, filepath.Join(base, "acme", "shop.git"), "rev-parse", "main")
	f.spec.SHA = f.spec.Ref
	w, home := newTestRunner(t, f, base, fakeClaude(t, `mkdir -p evidence/sub evidence/.git
echo png > evidence/shot.png
echo log > evidence/sub/run.log
echo secret > evidence/.git/config
echo tok > evidence/git-credentials
echo tok > evidence/sub/hosts.yml
ln -s "$HOME/.config/chuck-worker/git-credentials" evidence/link
echo '`+okResult+`'`))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, ev, _ := f.posted()
	if v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	var names []string
	tr := tar.NewReader(bytes.NewReader(ev))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("evidence tar: %v", err)
		}
		names = append(names, h.Name)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "shot.png,sub/run.log" {
		t.Errorf("evidence tar holds %v; want only shot.png and sub/run.log", names)
	}
	args := readFile(t, filepath.Join(home, "claude.args"))
	if !strings.Contains(args, "--allowedTools\nRead,Glob,Grep,Write(evidence/**),Edit(evidence/**),Bash(npx playwright:*),Bash(node:*),Bash(curl:*)\n") ||
		strings.Contains(args, "--dangerously-skip-permissions") {
		t.Errorf("validate args:\n%s", args)
	}
	env := readFile(t, filepath.Join(home, "claude.env"))
	if !strings.Contains(env, "PLAYWRIGHT_BROWSERS_PATH=/ms-playwright\n") || !strings.Contains(env, "DEV_URL=https://dev.example.com\n") || !strings.Contains(env, "TEST_USER=demo\n") ||
		strings.Contains(env, "CHUCK_RUN_TOKEN") || strings.Contains(env, "PATH=/evil") {
		t.Errorf("validate env:\n%s", env)
	}
	if h := gitT(t, filepath.Join(home, "work", "repo"), "rev-parse", "HEAD"); h != f.spec.SHA {
		t.Errorf("HEAD %s; want %s", h, f.spec.SHA)
	}
}

func TestEvidenceOverCapIsCut(t *testing.T) {
	dir := t.TempDir()
	big := bytes.Repeat([]byte("x"), worker.MaxEvidence+10)
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	ev, err := evidenceTar(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != worker.MaxEvidence+1 {
		t.Errorf("tar is %d bytes; want it cut a byte past the cap so chuck drops it", len(ev))
	}
}

func TestNonZeroExitStillPosts(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	w, _ := newTestRunner(t, f, origin(t), fakeClaude(t, "echo 'API Error: overloaded' >&2\nexit 3"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || v.ExitCode == nil || *v.ExitCode != 3 || !strings.Contains(v.Error, "exited 3") {
		t.Fatalf("verdict %+v", v)
	}
	if !strings.Contains(v.LogTail, "API Error: overloaded") {
		t.Errorf("log tail %q", v.LogTail)
	}
}

func TestErrorResultWithoutStructuredOutputPosts(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	w, _ := newTestRunner(t, f, origin(t), fakeClaude(t, `echo '{"type":"result","subtype":"error_max_turns","is_error":true,"usage":{"input_tokens":1}}'`))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || !strings.Contains(v.Error, "error_max_turns") || len(v.Usage) == 0 {
		t.Fatalf("verdict %+v", v)
	}
}

func TestCheckoutFailurePostsError(t *testing.T) {
	spec := baseSpec("sweep")
	spec.Ref, spec.Push = "no-such-branch", "no-such-branch"
	f := newFakeChuck(t, spec)
	w, home := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, _, _ := f.posted()
	if v == nil || !strings.HasPrefix(v.Error, "checkout:") || v.ExitCode != nil {
		t.Fatalf("verdict %+v", v)
	}
	if _, err := os.Stat(filepath.Join(home, "claude.args")); err == nil {
		t.Error("claude ran without a checkout")
	}
}

func TestVerdictRetriesThenStopsOn409(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	f.failPost.Store(2)
	w, _ := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, n := f.posted(); n != 3 {
		t.Errorf("posted %d times; want two 503s then success", n)
	}

	f2 := newFakeChuck(t, baseSpec("review"))
	f2.postCode = http.StatusConflict
	w2, _ := newTestRunner(t, f2, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	if err := w2.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, n := f2.posted(); n != 1 {
		t.Errorf("posted %d times after a 409; want 1", n)
	}
}

func TestVerdictGivesUpAfterRetryWindow(t *testing.T) {
	f := newFakeChuck(t, baseSpec("review"))
	f.failPost.Store(1 << 20)
	w, _ := newTestRunner(t, f, origin(t), fakeClaude(t, "echo '"+okResult+"'"))
	w.retryFor = 200 * time.Millisecond
	if err := w.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded though no verdict landed")
	}
}

func TestRunNeedsTheRunVariables(t *testing.T) {
	env := map[string]string{"CHUCK_URL": "http://x", "CHUCK_RUN_ID": "abc", "CHUCK_RUN_TOKEN": "t", "HOME": "/tmp"}
	var out bytes.Buffer
	if code := run(context.Background(), func(k string) string { return env[k] }, &out); code != 2 {
		t.Errorf("exit %d; want 2 for a bad run id", code)
	}
}

func TestValidRepo(t *testing.T) {
	for s, want := range map[string]bool{"acme/shop": true, "a.b/c-d_e": true, "acme": false, "../x": false,
		"acme/..": false, "-o/x": false, "a/b/c": false, "a/b c": false} {
		if validRepo(s) != want {
			t.Errorf("validRepo(%q) = %v", s, !want)
		}
	}
}

func validateSpec(t *testing.T, f *fakeChuck, base string) {
	f.spec.Ref = gitT(t, filepath.Join(base, "acme", "shop.git"), "rev-parse", "main")
	f.spec.SHA = f.spec.Ref
}

func TestValidateRunsSetupFirst(t *testing.T) {
	f := newFakeChuck(t, baseSpec("validate"))
	base := origin(t)
	validateSpec(t, f, base)
	f.spec.Setup = `echo "setting up for $BASE_URL"; env > "$HOME/setup.env"; touch node_modules_ready`
	// claude must see what setup left behind.
	w, home := newTestRunner(t, f, base, fakeClaude(t, `test -f node_modules_ready || exit 9
echo '`+okResult+`'`))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, ev, _ := f.posted()
	if v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	env := readFile(t, filepath.Join(home, "setup.env"))
	if !strings.Contains(env, "TEST_USER=demo\n") || !strings.Contains(env, "BASE_URL=https://dev.example.com\n") ||
		strings.Contains(env, "ANTHROPIC_") || strings.Contains(env, runToken) || strings.Contains(env, "CHUCK_") {
		t.Errorf("setup env:\n%s", env)
	}
	if env := readFile(t, filepath.Join(home, "claude.env")); !strings.Contains(env, "BASE_URL=https://dev.example.com\n") {
		t.Errorf("claude env has no BASE_URL:\n%s", env)
	}
	prompt := readFile(t, filepath.Join(home, "claude.prompt"))
	if !strings.HasPrefix(prompt, "do the thing") || !strings.Contains(prompt, "### Setup result") || !strings.Contains(prompt, "It succeeded.") {
		t.Errorf("prompt:\n%s", prompt)
	}
	if log := tarFile(t, ev, "setup.log"); log != "setting up for https://dev.example.com\n" {
		t.Errorf("setup.log in evidence: %q", log)
	}
}

func TestFailedSetupStillRunsClaude(t *testing.T) {
	f := newFakeChuck(t, baseSpec("validate"))
	base := origin(t)
	validateSpec(t, f, base)
	f.spec.Setup = "echo npm broke >&2; exit 4"
	w, home := newTestRunner(t, f, base, fakeClaude(t, "echo '"+okResult+"'"))
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := f.posted(); v == nil || v.Error != "" {
		t.Fatalf("verdict %+v", v)
	}
	prompt := readFile(t, filepath.Join(home, "claude.prompt"))
	if !strings.Contains(prompt, "It failed: exit status 4.") || !strings.Contains(prompt, "`undetermined`") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestSetupGetsHalfTheTimeLeft(t *testing.T) {
	f := newFakeChuck(t, baseSpec("validate"))
	base := origin(t)
	validateSpec(t, f, base)
	f.spec.Setup = "sleep 60"
	w, home := newTestRunner(t, f, base, fakeClaude(t, "echo '"+okResult+"'"))
	w.grace = 0
	f.spec.Deadline = time.Now().Add(4 * time.Second)
	start := time.Now()
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3500*time.Millisecond {
		t.Errorf("run took %s; setup should have been stopped at about 2s", took)
	}
	if prompt := readFile(t, filepath.Join(home, "claude.prompt")); !strings.Contains(prompt, "was stopped after") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestSetupLogIsNotFollowedThroughALink(t *testing.T) {
	dir := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, "evidence")); err != nil {
		t.Fatal(err)
	}
	if f := openEvidence(dir, "setup.log"); f != nil {
		_ = f.Close()
		t.Error("opened setup.log through a linked evidence/")
	}
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "evidence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "x"), filepath.Join(dir, "evidence", "setup.log")); err != nil {
		t.Fatal(err)
	}
	if f := openEvidence(dir, "setup.log"); f != nil {
		_ = f.Close()
		t.Error("opened setup.log through a link")
	}
	if _, err := os.Stat(filepath.Join(target, "x")); err == nil {
		t.Error("wrote through the link")
	}
}

func tarFile(t *testing.T, tb []byte, name string) string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(tb))
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("%s not in evidence: %v", name, err)
		}
		if h.Name == name {
			b, _ := io.ReadAll(tr)
			return string(b)
		}
	}
}
