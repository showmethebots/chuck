package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/egress"
	"github.com/showmethebots/chuck/internal/worker"
)

const (
	// refreshEvery is how often the GitHub token is re-minted. Installation
	// tokens live an hour, so a push in minute 80 of a build uses a token
	// minted in minute 45.
	refreshEvery = 45 * time.Minute
	// grace is how long before chuck's deadline the worker stops claude,
	// leaving time to push and post before the watcher steps in.
	grace = 5 * time.Minute
	// killAfter is how long claude gets after SIGTERM before SIGKILL.
	killAfter = 30 * time.Second
	// retryFor bounds the verdict post's retries, long enough to cover a
	// chuck deploy.
	retryFor = 10 * time.Minute
	// logTail is how much of the log the verdict carries.
	logTail = 64 << 10
	// maxOutput bounds claude's stdout kept for parsing.
	maxOutput = 8 << 20
)

// validateTools is the whole tool set a validate run gets: it reads the
// repo, writes only under evidence/, and drives the dev deploy.
var validateTools = []string{
	"Read", "Glob", "Grep",
	"Write(evidence/**)", "Edit(evidence/**)",
	"Bash(npx playwright:*)", "Bash(node:*)", "Bash(curl:*)",
}

// commit identity for a timeout push when the image sets none. The .invalid
// TLD is reserved, so it can never be a real address.
const (
	commitName  = "chuck-worker"
	commitEmail = "chuck-worker@users.invalid"
)

type runner struct {
	url   string // chuck, no trailing slash
	id    int64
	token string // the run token
	home  string
	path  string // PATH for git and claude
	// browsers is the image's PLAYWRIGHT_BROWSERS_PATH, passed to claude.
	browsers string

	claude     string // claude binary
	cloneBase  string // repo URLs are cloneBase + owner/name + ".git"
	client     *http.Client
	refresh    time.Duration
	grace      time.Duration
	killAfter  time.Duration
	retryFor   time.Duration
	retryFirst time.Duration
	now        func() time.Time

	log *tailLog

	// confine, when set, confines the run's egress before any command
	// starts and returns what undoes it (confineRoot when chuck-worker
	// starts as root). Nil leaves egress unconfined.
	confine func(worker.Spec) (func(), error)
	// start starts a command; nil means cmd.Start. Confined, it starts
	// it inside the egress namespace.
	start func(*exec.Cmd) error
	// proxyEnv is added to every command's environment when confined.
	proxyEnv []string

	egressMu sync.Mutex
	refused  []egress.Event
}

func newWorker(url string, id int64, token, home, path string, stderr io.Writer) *runner {
	return &runner{
		url: strings.TrimRight(url, "/"), id: id, token: token, home: home, path: path,
		claude: "claude", cloneBase: "https://github.com/",
		client:  &http.Client{Timeout: 5 * time.Minute},
		refresh: refreshEvery, grace: grace, killAfter: killAfter,
		retryFor: retryFor, retryFirst: 2 * time.Second, now: time.Now,
		log: &tailLog{out: stderr, max: logTail},
	}
}

// credsFile is git's credential store; ghHosts is gh's hosts file. Both
// live under HOME, outside the clone, and are excluded from git anyway.
func (w *runner) credsFile() string {
	return filepath.Join(w.home, ".config", "chuck-worker", "git-credentials")
}
func (w *runner) ghHosts() string { return filepath.Join(w.home, ".config", "gh", "hosts.yml") }
func (w *runner) workDir() string { return filepath.Join(w.home, "work") }

func (w *runner) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(w.log, "chuck-worker: "+format+"\n", args...)
}

// outcome is what the verdict reports.
type outcome struct {
	structured json.RawMessage
	usage      json.RawMessage
	err        string
	exitCode   *int
	evidence   []byte
}

// Run does one run end to end. It returns an error only when no verdict
// could be posted.
func (w *runner) Run(ctx context.Context) error {
	start := w.now()
	spec, err := w.fetchSpec(ctx)
	if err != nil {
		// Without a spec the run never left launching, so chuck refuses a
		// verdict; its watcher fails the run.
		return fmt.Errorf("fetch spec: %w", err)
	}
	w.logf("run %d: %s %s attempt %d, ref %s", spec.RunID, spec.Repo, spec.Stage, spec.Attempt, spec.Ref)
	var out outcome
	if w.confine == nil {
		w.logf("egress is not confined: chuck-worker did not start as root")
		out = w.work(ctx, spec)
	} else if stop, err := w.confine(spec); err != nil {
		out = outcome{err: "egress: " + err.Error()}
	} else {
		defer stop()
		out = w.work(ctx, spec)
	}
	return w.postVerdict(context.WithoutCancel(ctx), spec, out, w.now().Sub(start))
}

func (w *runner) work(ctx context.Context, spec worker.Spec) outcome {
	if err := w.refreshToken(ctx); err != nil {
		return outcome{err: "github token: " + err.Error()}
	}
	stopRefresh := w.keepRefreshing(ctx)
	defer stopRefresh()

	dir := filepath.Join(w.workDir(), "repo")
	if err := w.checkout(ctx, spec, dir); err != nil {
		return outcome{err: "checkout: " + err.Error()}
	}
	stage := config.Stage(spec.Stage)
	if stage == config.StageValidate && strings.TrimSpace(spec.Setup) != "" {
		spec.Prompt += w.runSetup(ctx, spec, dir)
	}
	out, timedOut := w.runClaude(ctx, spec, dir)
	if timedOut && spec.Push != "" && (stage == config.StageBuild || stage == config.StageSweep) {
		// So the next attempt starts from here.
		if err := w.pushTree(context.WithoutCancel(ctx), dir, spec); err != nil {
			w.logf("push on timeout: %v", err)
		}
	}
	if stage == config.StageValidate {
		ev, err := evidenceTar(filepath.Join(dir, "evidence"), map[string][]byte{"egress.log": w.egressEvidence()})
		if err != nil {
			w.logf("evidence: %v", err)
		}
		out.evidence = ev
	}
	return out
}

// api calls chuck's run API with the run token.
func (w *runner) api(ctx context.Context, method, route string, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("%s/api/runs/%d/%s", w.url, w.id, route), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+w.token)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return w.client.Do(req)
}

// errFinal is an answer that retrying will not change.
type errFinal struct{ msg string }

func (e errFinal) Error() string { return e.msg }

// getJSON fetches route into v, retrying a chuck that is down or
// restarting; a 4xx is final.
func (w *runner) getJSON(ctx context.Context, route string, v any) error {
	return w.retry(ctx, func() error {
		resp, err := w.api(ctx, http.MethodGet, route, nil, "")
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode/100 == 4 {
			return errFinal{fmt.Sprintf("%s: %d %s", route, resp.StatusCode, oneLine(string(b)))}
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %d %s", route, resp.StatusCode, oneLine(string(b)))
		}
		if err := json.Unmarshal(b, v); err != nil {
			return errFinal{fmt.Sprintf("%s: %v", route, err)}
		}
		return nil
	})
}

// retry calls f with backoff until it succeeds, fails finally, or
// retryFor passes.
func (w *runner) retry(ctx context.Context, f func() error) error {
	end := w.now().Add(w.retryFor)
	wait := w.retryFirst
	for {
		err := f()
		var final errFinal
		if err == nil || errors.As(err, &final) {
			return err
		}
		if !w.now().Add(wait).Before(end) {
			return err
		}
		w.logf("%v; retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

func (w *runner) fetchSpec(ctx context.Context) (worker.Spec, error) {
	var s worker.Spec
	err := w.getJSON(ctx, "spec", &s)
	return s, err
}

// refreshToken mints a GitHub token and writes it where git and gh read
// it. Each file is replaced by rename, so a reader never sees half a token.
func (w *runner) refreshToken(ctx context.Context) error {
	var t struct {
		Token string `json:"token"`
	}
	if err := w.getJSON(ctx, "token", &t); err != nil {
		return err
	}
	if t.Token == "" || strings.ContainsAny(t.Token, "\r\n :@/") {
		return errors.New("chuck sent an unusable token")
	}
	if err := writeSecret(w.credsFile(), "https://x-access-token:"+t.Token+"@github.com\n"); err != nil {
		return err
	}
	return writeSecret(w.ghHosts(), "github.com:\n    oauth_token: "+t.Token+"\n    user: x-access-token\n    git_protocol: https\n")
}

func writeSecret(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// keepRefreshing re-mints the token every refresh until stopped. A failed
// refresh is retried each minute; the old token may still have time left.
func (w *runner) keepRefreshing(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		next := w.refresh
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(next):
			}
			if err := w.refreshToken(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				w.logf("refresh github token: %v", err)
				next = min(time.Minute, w.refresh)
				continue
			}
			w.logf("refreshed the github token")
			next = w.refresh
		}
	}()
	return func() { cancel(); <-done }
}

func (w *runner) git(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = w.gitEnv()
	cmd.Stdout, cmd.Stderr = w.log, w.log
	if err := w.runCmd(cmd); err != nil {
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
}

func (w *runner) gitEnv() []string {
	return append([]string{"PATH=" + w.path, "HOME=" + w.home, "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1"}, w.proxyEnv...)
}

// checkout clones the repo and checks out the spec's ref. Build and sweep
// get a local branch named for Push; a build branch that does not exist
// yet starts from Base. Validate gets the deployed commit, detached.
func (w *runner) checkout(ctx context.Context, spec worker.Spec, dir string) error {
	if !validRepo(spec.Repo) || spec.Ref == "" || strings.HasPrefix(spec.Ref, "-") || strings.HasPrefix(spec.Push, "-") ||
		strings.HasPrefix(spec.Base, "-") {
		return fmt.Errorf("spec names repo %q ref %q push %q base %q", spec.Repo, spec.Ref, spec.Push, spec.Base)
	}
	global := [][]string{
		{"credential.helper", "store --file=" + w.credsFile()},
		{"push.default", "current"},
		{"push.autoSetupRemote", "true"},
	}
	for _, kv := range global {
		if err := w.git(ctx, w.home, "config", "--global", kv[0], kv[1]); err != nil {
			return err
		}
	}
	for _, kv := range [][]string{{"user.name", commitName}, {"user.email", commitEmail}} {
		if w.git(ctx, w.home, "config", "--global", "--get", kv[0]) != nil {
			if err := w.git(ctx, w.home, "config", "--global", kv[0], kv[1]); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := w.git(ctx, w.home, "clone", "--no-tags", "--", w.cloneBase+spec.Repo+".git", dir); err != nil {
		return err
	}
	exclude := "\n/evidence/\n" + filepath.Base(w.credsFile()) + "\n" + filepath.Base(w.ghHosts()) + "\n"
	if err := appendFile(filepath.Join(dir, ".git", "info", "exclude"), exclude); err != nil {
		return err
	}
	fetched := w.git(ctx, dir, "fetch", "--no-tags", "origin", "--", spec.Ref) == nil
	switch {
	case fetched && spec.Push != "":
		return w.git(ctx, dir, "checkout", "-B", spec.Push, "FETCH_HEAD")
	case fetched:
		return w.git(ctx, dir, "checkout", "--detach", "FETCH_HEAD")
	case spec.Push != "" && spec.Push == spec.Ref && config.Stage(spec.Stage) == config.StageBuild && spec.Base != "":
		w.logf("%s does not exist yet; branching from %s", spec.Ref, spec.Base)
		return w.git(ctx, dir, "checkout", "--no-track", "-B", spec.Push, "origin/"+spec.Base)
	default:
		return fmt.Errorf("could not fetch %s", spec.Ref)
	}
}

func validRepo(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	valid := func(p string) bool {
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "-") {
			return false
		}
		for _, r := range p {
			if !strings.ContainsRune("-_.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", r) {
				return false
			}
		}
		return true
	}
	return ok && valid(owner) && valid(name)
}

func appendFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	return errors.Join(err, f.Close())
}

// claudeArgs are the flags for the spec's stage. The prompt goes on stdin.
func claudeArgs(spec worker.Spec) []string {
	args := []string{"-p", "--output-format", "json", "--json-schema", string(spec.Schema),
		"--model", spec.Model, "--max-turns", strconv.Itoa(spec.MaxTurns)}
	if config.Stage(spec.Stage) == config.StageValidate {
		return append(args, "--allowedTools", strings.Join(validateTools, ","))
	}
	// claude never runs as root (confineRoot drops to the worker user
	// first), so this is allowed. The worker's GitHub token and the egress
	// namespace, not a permission prompt, bound what it can do.
	return append(args, "--dangerously-skip-permissions")
}

// claudeEnv is all claude sees: no CHUCK_ variable, and the run token only
// as the proxy's key.
func (w *runner) claudeEnv(spec worker.Spec) []string {
	var env []string
	if config.Stage(spec.Stage) == config.StageValidate {
		for k, v := range spec.Env {
			if k == "" || strings.ContainsAny(k, "=\x00") || strings.HasPrefix(k, "CHUCK_") || strings.HasPrefix(k, "ANTHROPIC_") ||
				k == "PATH" || k == "HOME" {
				continue
			}
			env = append(env, k+"="+v)
		}
		if spec.DevURL != "" {
			// BASE_URL too, so an e2e_command of plain `npx playwright
			// test` reaches dev and fits Bash(npx playwright:*).
			env = append(env, "DEV_URL="+spec.DevURL, "BASE_URL="+spec.DevURL)
		}
	}
	if w.browsers != "" {
		// The image installs Chromium here, not under HOME.
		env = append(env, "PLAYWRIGHT_BROWSERS_PATH="+w.browsers)
	}
	return append(env, w.gitEnv()...) // later entries win
}

func (w *runner) claudeEnvFull(spec worker.Spec) []string {
	return append(w.claudeEnv(spec),
		"ANTHROPIC_BASE_URL="+strings.TrimRight(spec.Anthropic, "/"),
		"ANTHROPIC_API_KEY="+w.token,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	)
}

// claudeResult is the part of --output-format json the worker reads.
type claudeResult struct {
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            json.RawMessage `json:"usage"`
}

// runClaude runs claude until it exits or the worker's own deadline,
// grace before chuck's. timedOut is true when the worker stopped it.
func (w *runner) runClaude(ctx context.Context, spec worker.Spec, dir string) (outcome, bool) {
	cmd := exec.Command(w.claude, claudeArgs(spec)...)
	cmd.Dir = dir
	cmd.Env = w.claudeEnvFull(spec)
	cmd.Stdin = strings.NewReader(spec.Prompt)
	stdout := &capBuffer{max: maxOutput, drop: true}
	cmd.Stdout = io.MultiWriter(stdout, w.log)
	cmd.Stderr = w.log
	// Its own process group, so a stop reaches whatever claude started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := w.startCmd(cmd); err != nil {
		return outcome{err: "start claude: " + err.Error()}, false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	stopAt := spec.Deadline.Add(-w.grace)
	timer := time.NewTimer(max(stopAt.Sub(w.now()), 0))
	defer timer.Stop()
	var waitErr error
	reason := ""
	select {
	case waitErr = <-done:
	case <-timer.C:
		reason = "timeout"
	case <-ctx.Done():
		reason = "stopped"
	}
	if reason != "" {
		w.logf("%s: stopping claude", reason)
		w.stopGroup(cmd, done)
		code := cmd.ProcessState.ExitCode()
		return outcome{err: reason, exitCode: &code, usage: parseUsage(stdout.Bytes())}, reason == "timeout"
	}
	code := cmd.ProcessState.ExitCode()
	out := outcome{exitCode: &code}
	var res claudeResult
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
		out.err = fmt.Sprintf("claude exited %d without a json result", code)
		if waitErr != nil && code < 0 {
			out.err = "claude: " + waitErr.Error()
		}
		return out, false
	}
	out.usage = res.Usage
	if len(res.StructuredOutput) > 0 && string(res.StructuredOutput) != "null" {
		out.structured = res.StructuredOutput
		return out, false
	}
	out.err = fmt.Sprintf("claude exited %d with no structured output", code)
	if res.Subtype != "" {
		out.err += " (" + res.Subtype + ")"
	}
	return out, false
}

func parseUsage(b []byte) json.RawMessage {
	var res claudeResult
	if json.Unmarshal(bytes.TrimSpace(b), &res) != nil {
		return nil
	}
	return res.Usage
}

// pushTree commits whatever claude left and pushes it to the stage's
// branch. Never a force push: if the branch moved, the push fails and
// the log says so.
func (w *runner) pushTree(ctx context.Context, dir string, spec worker.Spec) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := w.git(ctx, dir, "add", "-A"); err != nil {
		return err
	}
	if w.git(ctx, dir, "diff", "--cached", "--quiet") != nil {
		msg := fmt.Sprintf("Work in progress at the run deadline\n\nchuck run %d (%s, attempt %d) stopped before it finished.", spec.RunID, spec.Stage, spec.Attempt)
		if err := w.git(ctx, dir, "commit", "--no-verify", "-q", "-m", msg); err != nil {
			return err
		}
	}
	return w.git(ctx, dir, "push", "--no-verify", "origin", "HEAD:refs/heads/"+spec.Push)
}

// evidenceTar tars the regular files under dir. Links, anything under a
// .git directory and the token files are left out. The tar stops a byte
// past worker.MaxEvidence, so chuck sees it is over and drops it whole.
//
// own holds the files chuck-worker writes itself, by name at the top of
// the evidence. They go first, and a file of the same name under dir is
// left out whether or not own has content for it, so neither claude nor
// the repo can stand in for one. A nil value adds nothing.
func evidenceTar(dir string, own map[string][]byte) ([]byte, error) {
	buf := &capBuffer{max: worker.MaxEvidence + 1}
	tw := tar.NewWriter(buf)
	names := slices.Sorted(maps.Keys(own))
	for _, name := range names {
		b := own[name]
		if b == nil {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)),
			Typeflag: tar.TypeReg, ModTime: time.Now()}); err != nil {
			return evidenceDone(buf, tw, err)
		}
		if _, err := tw.Write(b); err != nil {
			return evidenceDone(buf, tw, err)
		}
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if buf.Len() == 0 {
			return nil, nil
		}
		return evidenceDone(buf, tw, nil)
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch d.Name() {
		case "git-credentials", "hosts.yml":
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if _, ok := own[filepath.ToSlash(rel)]; ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: info.Size(),
			Typeflag: tar.TypeReg, ModTime: info.ModTime()}); err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	})
	return evidenceDone(buf, tw, err)
}

// evidenceDone ends evidenceTar. A tar that filled up is returned as it
// is, a byte over the cap.
func evidenceDone(buf *capBuffer, tw *tar.Writer, err error) ([]byte, error) {
	if errors.Is(err, errFull) {
		return buf.Bytes(), nil
	}
	if err != nil {
		return buf.Bytes(), err
	}
	_ = tw.Close()
	return buf.Bytes(), nil
}

// postVerdict posts the outcome, retrying for retryFor. 409 (the run has
// ended) and 422 (chuck took it but the schema failed) stop the retries.
func (w *runner) postVerdict(ctx context.Context, spec worker.Spec, out outcome, took time.Duration) error {
	if out.err != "" {
		w.logf("verdict: error %q", out.err)
	}
	post := worker.VerdictPost{
		StructuredOutput: out.structured, Error: out.err, ExitCode: out.exitCode,
		DurationMS: took.Milliseconds(), Usage: out.usage,
	}
	post.LogTail = w.log.String()
	vb, err := json.Marshal(post)
	if err != nil {
		return err
	}
	body := &bytes.Buffer{}
	mw := multipart.NewWriter(body)
	part, _ := mw.CreateFormField("verdict")
	_, _ = part.Write(vb)
	if config.Stage(spec.Stage) == config.StageValidate && len(out.evidence) > 0 {
		ep, _ := mw.CreateFormFile("evidence", "evidence.tar")
		_, _ = ep.Write(out.evidence)
	}
	if err := mw.Close(); err != nil {
		return err
	}
	return w.retry(ctx, func() error {
		resp, err := w.api(ctx, http.MethodPost, "verdict", bytes.NewReader(body.Bytes()), mw.FormDataContentType())
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		switch {
		case resp.StatusCode == http.StatusOK:
			w.logf("verdict posted")
			return nil
		case resp.StatusCode == http.StatusConflict:
			w.logf("verdict: the run had already ended")
			return nil
		case resp.StatusCode == http.StatusUnprocessableEntity:
			w.logf("verdict recorded as invalid: %s", oneLine(string(b)))
			return nil
		case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode/100 == 5:
			return fmt.Errorf("verdict: %d %s", resp.StatusCode, oneLine(string(b)))
		default:
			return errFinal{fmt.Sprintf("verdict: %d %s", resp.StatusCode, oneLine(string(b)))}
		}
	})
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

var errFull = errors.New("buffer full")

// capBuffer keeps the first max bytes written to it and then refuses,
// or with drop set discards the rest without an error.
type capBuffer struct {
	bytes.Buffer
	max  int
	drop bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	room := max(b.max-b.Len(), 0)
	if len(p) > room {
		b.Buffer.Write(p[:room])
		if b.drop {
			return len(p), nil
		}
		return room, errFull
	}
	return b.Buffer.Write(p)
}

// tailLog copies everything to out and keeps the last max bytes.
type tailLog struct {
	mu  sync.Mutex
	out io.Writer
	max int
	buf []byte
}

func (l *tailLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.out != nil {
		_, _ = l.out.Write(p)
	}
	l.buf = append(l.buf, p...)
	if over := len(l.buf) - l.max; over > 0 {
		l.buf = append(l.buf[:0], l.buf[over:]...)
	}
	return len(p), nil
}

func (l *tailLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf)
}

// runSetup runs validate's setup command before claude starts, as the
// image's non-root user, with the env claude gets minus the proxy key. It
// may use half the time left before the worker's own deadline. Its output
// goes to the log and to evidence/setup.log. A failed setup does not fail
// the run: the returned text, added to the prompt, tells claude what
// happened.
func (w *runner) runSetup(ctx context.Context, spec worker.Spec, dir string) string {
	var out io.Writer = w.log
	if f := openEvidence(dir, "setup.log"); f != nil {
		defer func() { _ = f.Close() }()
		out = io.MultiWriter(f, w.log)
	}
	cmd := exec.Command("bash", "-c", spec.Setup)
	cmd.Dir = dir
	cmd.Env = w.claudeEnv(spec)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	w.logf("running validate setup")
	result := ""
	if err := w.startCmd(cmd); err != nil {
		result = "could not start: " + err.Error()
	} else {
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		limit := max(spec.Deadline.Add(-w.grace).Sub(w.now())/2, 0)
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case err := <-done:
			if err != nil {
				result = "failed: " + err.Error()
			}
		case <-timer.C:
			w.stopGroup(cmd, done)
			result = fmt.Sprintf("was stopped after %s, half the time the run had left", limit.Round(time.Second))
		case <-ctx.Done():
			w.stopGroup(cmd, done)
			result = "was stopped"
		}
	}
	w.logf("validate setup: %s", cmp.Or(result, "succeeded"))
	note := "\n\n### Setup result\n\nchuck-worker ran the setup command before you started, so do not run it again. "
	if result == "" {
		return note + "It succeeded. Its output is in `evidence/setup.log`.\n"
	}
	return note + "It " + result + ". Its output, if any, is in `evidence/setup.log`. " +
		"The regression checks may not run without it: report any you cannot run as `undetermined` and say why in `notes`.\n"
}

// openEvidence creates evidence/<name>, or returns nil when evidence/ is
// not a plain directory or the file already exists (the repo, or claude,
// could make either a link).
func openEvidence(dir, name string) *os.File {
	ev := filepath.Join(dir, "evidence")
	if err := os.Mkdir(ev, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil
	}
	if fi, err := os.Lstat(ev); err != nil || !fi.IsDir() {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(ev, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	return f
}

// stopGroup sends SIGTERM to cmd's process group, then SIGKILL after
// killAfter, and waits for cmd to exit.
func (w *runner) stopGroup(cmd *exec.Cmd, done <-chan error) {
	pg := -cmd.Process.Pid
	_ = syscall.Kill(pg, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(w.killAfter):
		_ = syscall.Kill(pg, syscall.SIGKILL)
		<-done
	}
}
