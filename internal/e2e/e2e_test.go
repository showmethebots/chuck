//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor/doctortest"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/worker"
)

const tinkerBot = int64(42)

const validLoop = `{
  "default_branch": "main", "wip_limit": 1, "merge_method": "SQUASH", "builders": ["tinker"],
  "auto_advance": true, "auto_merge": true, "auto_promote": false, "ratchet": true,
  "limits": {"review_rounds": 3, "stale_hours": 6},
  "models": {"default": "claude-sonnet-5-5"}, "max_turns": {"default": 60},
  "machines": {"default": "shared-cpu-2x:2048"},
  "risk_paths": ["db/migrations/**"],
  "deploy": {"dev_url": "https://dev.example.com", "dev_workflow": "deploy-dev", "prod_workflow": "deploy-prod.yml"},
  "validate": {"e2e_command": "npx playwright test", "smoke": []}
}`

const issueBody = "Add a login page.\n\n- [ ] AC-1: a user can log in\n"

// scenario is the test's whole world.
type scenario struct {
	t       *testing.T
	ctx     context.Context
	store   *memory.Store
	gh      *fakeGitHub
	eng     *engine.Engine
	repo    memory.Repo
	verdict string // where fake claude reads its answer
	head    string // the builder's commit
	merge   string // the squash commit on main
	hooks   int
	home    string // the workers' HOME
}

// git runs git in dir with no user or system config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t.invalid"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// remote builds the repo chuck-worker clones: main, the builder's branch
// and the squash commit the merge leaves on main.
func (s *scenario) remote(tmp string) string {
	t := s.t
	base := filepath.Join(tmp, "origin")
	bare := filepath.Join(base, "showmethebots", "demos.git")
	git(t, tmp, "init", "-q", "--bare", "-b", "main", bare)
	seed := filepath.Join(tmp, "seed")
	git(t, tmp, "clone", "-q", bare, seed)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(seed, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, seed, "add", name)
	}
	write("README", "demo\n")
	git(t, seed, "commit", "-q", "-m", "seed")
	git(t, seed, "push", "-q", "origin", "HEAD:main")
	git(t, seed, "checkout", "-q", "-b", "tinker/12-login")
	write("login.txt", "a login page\n")
	git(t, seed, "commit", "-q", "-m", "Add the login page (#12)")
	s.head = git(t, seed, "rev-parse", "HEAD")
	git(t, seed, "push", "-q", "origin", "tinker/12-login")
	git(t, seed, "checkout", "-q", "main")
	write("login.txt", "a login page\n")
	git(t, seed, "commit", "-q", "-m", "Add the login page (#13)")
	s.merge = git(t, seed, "rev-parse", "HEAD")
	git(t, seed, "push", "-q", "origin", "HEAD:main")
	return base
}

// launcher writes fake claude's answer for the run about to start, then
// starts the real worker binary. For a review it also posts the comment
// the verdict names, as the review session's gh would.
type launcher struct {
	*worker.Local
	s *scenario
}

func (l *launcher) Start(ctx context.Context, m worker.Machine) (string, string, error) {
	s := l.s
	run, err := s.store.RunByID(ctx, m.RunID)
	if err != nil {
		return "", "", err
	}
	item, err := s.store.ItemByID(ctx, run.ItemID)
	if err != nil {
		return "", "", err
	}
	// A Machine starts with an empty disk; the previous run's checkout goes.
	if err := os.RemoveAll(filepath.Join(s.home, "work")); err != nil {
		return "", "", err
	}
	v, err := s.answer(run.Stage, item)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(s.verdict, []byte(v), 0o644); err != nil {
		return "", "", err
	}
	return l.Local.Start(ctx, m)
}

func (s *scenario) answer(stage string, item memory.Item) (string, error) {
	switch config.Stage(stage) {
	case config.StageIntake:
		return `{"outcome":"ready_for_approval","summary":"One criterion.","criteria_ids":["AC-1"],"sub_issues":[],"supersedes":[],"questions":[]}`, nil
	case config.StageReview:
		body := "### PR review\n\nNo issues found at " + s.head + ". Ran: code-review, security-review.\n"
		url := fmt.Sprintf("https://github.com/showmethebots/demos/pull/%d#issuecomment-77", item.Number)
		s.gh.mu.Lock()
		s.gh.issue(item.Number).comments = append(s.gh.issue(item.Number).comments,
			github.IssueComment{ID: 77, HTMLURL: url, Body: body, User: github.User{ID: bot}})
		s.gh.mu.Unlock()
		sum := sha256.Sum256([]byte(body))
		return fmt.Sprintf(`{"outcome":"posted","summary":"Clean.","reviewed_sha":%q,"comment_url":%q,"comment_sha256":%q,"findings_count":0,"skills_not_run":[]}`,
			s.head, url, hex.EncodeToString(sum[:])), nil
	case config.StageValidate:
		return fmt.Sprintf(`{"outcome":"pass","summary":"All pass.","tested_sha":%q,"criteria":[{"id":"AC-1","result":"pass","evidence":["evidence/AC-1-login.spec.ts"],"notes":""}],`+
			`"regressions":[{"name":"e2e","result":"pass","evidence":[],"notes":""}]}`, s.merge), nil
	}
	return "", fmt.Errorf("no answer for stage %q", stage)
}

// deliver stores a webhook as the receiver would and wakes the engine.
func (s *scenario) deliver(event, action, body string) {
	s.t.Helper()
	s.hooks++
	payload := fmt.Sprintf(`{"action":%q,"installation":{"id":%d},"repository":{"id":%d,"full_name":"showmethebots/demos"},%s}`,
		action, instID, repoGHID, body)
	_, _, err := s.store.InsertWebhook(s.ctx, memory.Webhook{DeliveryID: fmt.Sprintf("e2e-%d", s.hooks), Event: event,
		Action: action, Repo: "showmethebots/demos", Payload: []byte(payload), ReceivedAt: time.Now()})
	if err != nil {
		s.t.Fatal(err)
	}
	s.eng.Notify()
}

// waitFor waits for cond, which an effect of a committed state makes true.
func (s *scenario) waitFor(what string, cond func() bool) {
	s.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	s.t.Fatalf("never saw %s", what)
}

// waitState waits for an item to reach state, and fails with where it got
// to and why if it does not.
func (s *scenario) waitState(kind string, number int, want string) {
	s.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	last := "no such item"
	for time.Now().Before(deadline) {
		if r, err := s.store.RepoByName(s.ctx, "showmethebots", "demos"); err == nil {
			s.repo = r
			if it, err := s.store.ItemByNumber(s.ctx, r.ID, kind, number); err == nil {
				if string(it.State) == want {
					return
				}
				last = string(it.State)
				if trs, err := s.store.Transitions(s.ctx, it.ID); err == nil && len(trs) > 0 {
					last += ": " + trs[len(trs)-1].Reason
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.t.Fatalf("%s #%d never reached %s; last %s", kind, number, want, last)
}

type tokens struct{}

func (tokens) WorkerToken(_ context.Context, _ memory.Repo, st config.Stage) (github.Token, error) {
	return github.Token{Value: "ghs_e2e", ExpiresAt: time.Now().Add(time.Hour), Permissions: github.StagePermissions[st]}, nil
}

func TestOneIssueFromIntakeToDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tmp := t.TempDir()
	s := &scenario{t: t, ctx: ctx, verdict: filepath.Join(tmp, "verdict.json")}

	// Build the worker before the process environment changes below.
	bin := filepath.Join(tmp, "chuck-worker")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/chuck-worker").CombinedOutput(); err != nil {
		t.Fatalf("build chuck-worker: %v\n%s", err, out)
	}
	base := s.remote(tmp)

	// The worker clones https://github.com/..., which the HOME it inherits
	// points at the local origin; claude is the script on PATH.
	home := filepath.Join(tmp, "home")
	bindir := filepath.Join(tmp, "bin")
	for _, d := range []string{home, bindir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitconfig := "[url \"file://" + base + "/\"]\n\tinsteadOf = https://github.com/\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	claude := "#!/bin/sh\ncat > /dev/null\nv=$(cat " + s.verdict + ") || exit 8\n" +
		"case \"$v\" in *tested_sha*) mkdir -p evidence; echo \"test('#12 AC-1', async () => {})\" > evidence/AC-1-login.spec.ts;; esac\n" +
		"printf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"usage\":{\"input_tokens\":3,\"output_tokens\":2},\"structured_output\":%s}\\n' \"$v\"\n"
	if err := os.WriteFile(filepath.Join(bindir, "claude"), []byte(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	s.home = home
	t.Setenv("HOME", home)
	t.Setenv("PATH", bindir+string(os.PathListSeparator)+os.Getenv("PATH"))

	st, err := memory.Open(ctx, filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.store = st
	s.gh = newFakeGitHub()
	s.gh.clock = time.Now
	s.gh.loopJSON = validLoop
	s.gh.users[tinkerBot] = github.User{ID: tinkerBot, Login: "tinker-minion[bot]", Type: "Bot"}
	s.gh.apps["tinker-minion"] = github.AppInfo{ID: 41, Slug: "tinker-minion",
		Permissions: map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "checks": "read"}}
	s.gh.issue(12).title, s.gh.issue(12).body = "Login page", issueBody

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s.eng = &engine.Engine{Store: st, GitHub: s.gh, Humans: []int64{human}, Log: log, CodeOwner: doctortest.CodeOwner,
		Builders: []config.Builder{{Name: "tinker", AppID: 41, BotID: tinkerBot, BranchPrefix: "tinker/"}},
		Tick:     150 * time.Millisecond, Retention: 720 * time.Hour}
	mgr := &worker.Manager{Store: st, Tokens: tokens{}, Verdicts: s.eng, Image: "local",
		WallClockCeiling: 10 * time.Minute, Log: log, Getenv: func(string) string { return "" },
		Spend: config.Spend{MonthlyUSD: 100, PerRepoMonthlyUSD: 60,
			Prices: map[string]config.Price{"claude-sonnet-5-5": {Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3}}},
		Claude: worker.Claude{APIKey: "sk-e2e"}, Poll: 200 * time.Millisecond,
		Revoke: func(context.Context, string) error { return nil }}
	mgr.Launcher = &launcher{Local: &worker.Local{Bin: bin}, s: s}
	srv := httptest.NewServer(mgr.Handler())
	mgr.URL = srv.URL
	s.eng.Launcher = mgr

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.eng.Run(ctx) }()
	go func() { defer wg.Done(); mgr.Watch(ctx) }()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		srv.Close()
		_ = st.Close()
	})

	label := func(event string, n int, name string, sender int64) string {
		if event == "issues" {
			// GitHub sends the body; approval records it.
			return fmt.Sprintf(`"issue":{"number":%d,"title":"t","body":%q},"label":{"name":%q},"sender":{"id":%d,"login":"x"}`, n, s.gh.issue(n).body, name, sender)
		}
		return fmt.Sprintf(`"number":%d,"pull_request":{"number":%d,"head":{"sha":%q},"base":{"ref":"main"}},"label":{"name":%q},"sender":{"id":%d,"login":"x"}`,
			n, n, s.head, name, sender)
	}

	// 1. A human labels the issue; intake runs in a real worker.
	s.gh.labelBy(12, loop.LabelIntake, human)
	s.deliver("issues", "labeled", label("issues", 12, loop.LabelIntake, human))
	s.waitState("issue", 12, "awaiting-approval")

	// 2. The human approves it; chuck checks and assigns the builder.
	s.gh.labelBy(12, loop.LabelReady, human)
	s.deliver("issues", "labeled", label("issues", 12, loop.LabelReady, human))
	s.waitState("issue", 12, "building")
	// An edit after approval changes nothing validate or the ratchet reads.
	s.gh.mu.Lock()
	s.gh.issue(12).body = "- [ ] AC-1: edited later\n- [ ] AC-2: added later\n"
	s.gh.mu.Unlock()
	if it, _ := s.store.ItemByNumber(ctx, s.repo.ID, "issue", 12); it.Builder != "tinker" {
		t.Fatalf("builder %q; want tinker", it.Builder)
	}

	// 3. The builder opens its PR and marks it ready: the handoff.
	s.gh.mu.Lock()
	pr := &github.PR{Number: 13, NodeID: "PR_13", State: "open", Body: "Closes #12", User: github.User{ID: tinkerBot, Login: "tinker-minion[bot]", Type: "Bot"}}
	pr.Head.SHA, pr.Head.Ref, pr.Base.Ref = s.head, "tinker/12-login", "main"
	pr.Head.Repo, pr.Base.Repo = &github.RepoRef{ID: repoGHID}, &github.RepoRef{ID: repoGHID}
	s.gh.prs[13] = pr
	s.gh.files[13] = []github.File{{Name: "login.txt"}}
	s.gh.issue(13)
	s.gh.mu.Unlock()
	s.deliver("pull_request", "ready_for_review", fmt.Sprintf(
		`"number":13,"pull_request":{"number":13,"draft":false,"head":{"sha":%q},"base":{"ref":"main"}},"sender":{"id":%d,"login":"x"}`, s.head, tinkerBot))

	// 4. A real review worker runs; its clean verdict merges with no human.
	s.waitState("pr", 13, "merging")
	// The state commits before its effects run, so wait for them.
	s.waitFor("the auto-merge and the chuck/loop status", func() bool {
		s.gh.mu.Lock()
		defer s.gh.mu.Unlock()
		return len(s.gh.merged) > 0 && len(s.gh.setStatus) > 0
	})
	s.gh.mu.Lock()
	merged, statuses := append([]string(nil), s.gh.merged...), append([]string(nil), s.gh.setStatus...)
	s.gh.mu.Unlock()
	if len(merged) != 1 || !strings.HasPrefix(merged[0], "#13 "+s.head) {
		t.Errorf("auto-merge calls %v; want one for #13 at %s", merged, s.head)
	}
	if len(statuses) != 1 || statuses[0] != s.head+" success" {
		t.Errorf("chuck/loop statuses %v; want success on the reviewed head only", statuses)
	}

	// 5. GitHub merges it and the dev deploy succeeds; validate runs.
	s.gh.mu.Lock()
	pr.State, pr.Merged, pr.MergeSHA = "closed", true, s.merge
	run := github.WorkflowRun{ID: 2, Name: "Deploy", Path: ".github/workflows/deploy-dev.yml", HeadSHA: s.merge,
		HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success"}
	run.HeadRepository.ID, run.Repository.ID = repoGHID, repoGHID
	s.gh.wfRuns[s.merge] = []github.WorkflowRun{run}
	s.gh.mu.Unlock()
	s.deliver("pull_request", "closed", fmt.Sprintf(
		`"number":13,"pull_request":{"number":13,"merged":true,"head":{"sha":%q}},"sender":{"id":1}`, s.head))
	s.waitState("pr", 13, "awaiting-prod-approval")

	// 6. The human approves prod; the dispatched prod deploy succeeds.
	s.gh.labelBy(13, loop.LabelApproveProd, human)
	s.deliver("pull_request", "labeled", label("pull_request", 13, loop.LabelApproveProd, human))
	s.waitState("pr", 13, "promoting")
	prod := github.WorkflowRun{ID: 4, Name: "Deploy prod", Path: ".github/workflows/deploy-prod.yml", HeadSHA: s.merge,
		HeadBranch: "main", Event: "workflow_dispatch", Status: "completed", Conclusion: "success",
		DisplayTitle: "Deploy " + s.merge, CreatedAt: time.Now().Add(time.Minute)}
	prod.HeadRepository.ID, prod.Repository.ID = repoGHID, repoGHID
	s.gh.mu.Lock()
	s.gh.dispatchRuns = []github.WorkflowRun{prod}
	s.gh.mu.Unlock()
	s.waitState("pr", 13, "done")
	s.waitState("issue", 12, "done")
	s.waitFor("the ratchet issue", func() bool {
		s.gh.mu.Lock()
		defer s.gh.mu.Unlock()
		return s.gh.issues[100] != nil
	})

	// 7. Done opened the ratchet issue, and it goes through intake itself.
	s.gh.mu.Lock()
	ratchet := s.gh.issues[100]
	s.gh.mu.Unlock()
	if ratchet == nil || ratchet.title != "Add e2e coverage for #12" {
		t.Fatalf("ratchet issue %+v", ratchet)
	}
	for _, want := range []string{"<!-- chuck:ratchet-of=12 -->", "AC-1-login.spec.ts", "a user can log in"} {
		if !strings.Contains(ratchet.body, want) {
			t.Errorf("ratchet body lacks %q:\n%s", want, ratchet.body)
		}
	}
	s.waitState("issue", 100, "awaiting-approval")
	if it, _ := s.store.ItemByNumber(ctx, s.repo.ID, "issue", 100); it.RatchetOf != 12 {
		t.Errorf("ratchet item %+v", it)
	}

	// Four runs happened (two intakes, a review, a validate); each ended
	// finished with a valid verdict, and the watcher recorded its worker
	// destroyed, as AGENTS.md's "workers are destroyed, not stopped" needs.
	var runs []memory.Run
	for _, n := range []struct {
		kind   string
		number int
		stage  string
	}{{"issue", 12, "intake"}, {"pr", 13, "review"}, {"pr", 13, "validate"}, {"issue", 100, "intake"}} {
		it, _ := s.store.ItemByNumber(ctx, s.repo.ID, n.kind, n.number)
		rs, err := s.store.RunsForItem(ctx, it.ID, n.stage)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, rs...)
	}
	if len(runs) != 4 {
		t.Fatalf("%d runs; want 4", len(runs))
	}
	for _, r := range runs {
		if r.Status != memory.RunFinished {
			t.Errorf("%s run %d ended %s", r.Stage, r.ID, r.Status)
		}
		if !json.Valid([]byte(r.VerdictJSON)) {
			t.Errorf("run %d verdict %q", r.ID, r.VerdictJSON)
		}
		deadline := time.Now().Add(20 * time.Second)
		for ; time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if cur, err := s.store.RunByID(ctx, r.ID); err == nil && !cur.DestroyedAt.IsZero() {
				break
			}
		}
		if cur, err := s.store.RunByID(ctx, r.ID); err != nil || cur.DestroyedAt.IsZero() {
			t.Errorf("%s run %d: worker never recorded destroyed (%v)", r.Stage, r.ID, err)
		}
	}
}
