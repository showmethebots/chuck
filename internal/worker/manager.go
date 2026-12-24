package worker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// Tokens mints a worker run's GitHub token: the one repository, the
// stage's permission set. engine.AppSource implements it.
type Tokens interface {
	WorkerToken(ctx context.Context, repo memory.Repo, stage config.Stage) (github.Token, error)
}

// Verdicts applies a run's verdict. *engine.Engine implements it.
type Verdicts interface {
	Verdict(ctx context.Context, v loop.VerdictInput, end memory.RunEnd) (loop.Result, error)
}

// Manager launches, serves, watches and destroys stage workers. It is the
// engine's Launcher.
type Manager struct {
	Store    *memory.Store
	Launcher Launcher
	Tokens   Tokens
	Verdicts Verdicts // set once the engine exists
	// URL is chuck as a worker reaches it: the base of the run API and the
	// Claude proxy.
	URL              string
	Image            string
	WallClockCeiling time.Duration
	Spend            config.Spend
	// Claude is chuck's Claude credentials, for the proxy. AnthropicURL
	// and AnthropicTransport override the upstream, for tests.
	Claude             Claude
	AnthropicURL       string
	AnthropicTransport http.RoundTripper
	// Getenv reads a repo's validate credentials (LOOP_ENV_<owner>_<repo>)
	// when its worker asks for its spec. They never go in the Machine
	// config or the runs row.
	Getenv func(string) string
	Log    *slog.Logger
	Now    func() time.Time

	// Watcher timings; zero means the spec's.
	Poll         time.Duration // 30 s
	StartTimeout time.Duration // how long a Machine may take to fetch its spec: 10 m
	Overrun      time.Duration // past the deadline before chuck stops it: 10 m
	StopGrace    time.Duration // SIGTERM to destroy: 60 s
	// ExitGrace is how long a Machine may outlive its verdict before the
	// watcher destroys it: 2 m.
	ExitGrace time.Duration

	// Revoke revokes a GitHub token a run was given; nil means
	// github.RevokeToken against api.github.com.
	Revoke func(ctx context.Context, token string) error

	// ProxyMemory bounds the request bodies the Claude proxy holds at
	// once; one run may hold half. Zero means 64 MiB.
	ProxyMemory int64

	mu       sync.Mutex
	minted   map[int64][]string // run id → GitHub tokens served, until the run ends
	proxyMem proxyBudget
}

var _ engine.Launcher = (*Manager)(nil)

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) log() *slog.Logger {
	if m.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return m.Log
}

// newToken is a run token: 32 random bytes. Only its hash is stored.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Launch starts a worker for one launch effect. The engine calls it with
// its lock held and only when the item has no open run. The order is the
// spec's: check spend, record the run with its token's hash and deadline,
// then create the Machine. A Machine that fails to start ends the run as
// failed before it started, so the tick's retry relaunches it as the same
// attempt.
func (m *Manager) Launch(ctx context.Context, req engine.LaunchRequest) error {
	now := m.now()
	if err := m.checkSpend(ctx, req.Repo.ID, now); err != nil {
		return err
	}
	stage := req.Stage
	attempt, err := m.Store.NextAttempt(ctx, req.Item.ID, string(stage))
	if err != nil {
		return err
	}
	p, err := m.prepare(ctx, req, attempt)
	if err != nil {
		return err
	}
	prompt, err := loop.Prompt(stage, p.context)
	if err != nil {
		return err
	}
	cred, err := m.credential(ctx, now)
	if err != nil {
		return err
	}
	if _, ok := m.Spend.PriceFor(req.Config.ModelFor(stage)); !ok {
		return &engine.Escalation{Reason: fmt.Sprintf("no price for model %q in config/chuck.yaml spend.prices; a run on it would count as free against the caps", req.Config.ModelFor(stage))}
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	run, err := m.Store.InsertRun(ctx, memory.Run{
		ItemID: req.Item.ID, Stage: string(stage), Image: m.Image, Model: req.Config.ModelFor(stage),
		Credential: cred, Prompt: prompt, SchemaName: loop.SchemaName(stage), Ref: p.ref, BaseRef: p.baseRef,
		TokenHash: memory.HashToken(token), DeadlineAt: now.Add(req.Config.WallClockFor(stage, m.WallClockCeiling)),
	}, now)
	if err != nil {
		return err
	}
	if run.Attempt != attempt {
		// Nothing else launches while the engine holds its lock; refuse
		// rather than run a prompt that names the wrong attempt.
		_ = m.Store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFailed, Reason: "attempt_moved"}, now)
		return fmt.Errorf("run %d is attempt %d, but its prompt was built for %d", run.ID, run.Attempt, attempt)
	}
	id, region, err := m.Launcher.Start(ctx, Machine{
		RunID: run.ID, Image: m.Image, Size: req.Config.MachineFor(stage),
		Env: map[string]string{
			EnvURL:   m.URL,
			EnvRunID: strconv.FormatInt(run.ID, 10),
			EnvToken: token,
		},
	})
	if err != nil {
		if eerr := m.Store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFailed, Reason: "launch_failed"}, m.now()); eerr != nil {
			m.log().Error("end run after a failed launch", "run", run.ID, "err", eerr.Error())
		}
		return fmt.Errorf("start machine for run %d: %w", run.ID, err)
	}
	if err := m.Store.SetRunMachine(ctx, run.ID, id, region); err != nil {
		// The watcher finds the run without a Machine and ends it after
		// StartTimeout; this Machine's own token dies with the run.
		m.log().Error("record machine", "run", run.ID, "machine", id, "err", err.Error())
		_ = m.Launcher.Destroy(ctx, id)
		return err
	}
	m.log().Info("worker launched", "run", run.ID, "stage", string(stage), "attempt", run.Attempt,
		"machine", id, "region", region, "credential", cred)
	return nil
}

// Destroy stops and destroys a run's Machine, for a cancelled run.
func (m *Manager) Destroy(ctx context.Context, runID int64) error {
	run, err := m.Store.RunByID(ctx, runID)
	if err != nil {
		return err
	}
	return m.destroy(ctx, run)
}

func (m *Manager) destroy(ctx context.Context, run memory.Run) error {
	m.revoke(ctx, run.ID)
	if run.MachineID == "" || !run.DestroyedAt.IsZero() {
		return nil
	}
	if err := m.Launcher.Destroy(ctx, run.MachineID); err != nil {
		return err
	}
	if err := m.Store.MarkRunDestroyed(ctx, run.ID, m.now()); err != nil && !errors.Is(err, memory.ErrStale) {
		return err
	}
	return nil
}

// remember keeps a GitHub token served to a run so it can be revoked when
// the run ends. It lives in memory only: a restart forgets it, and such a
// token lives out GitHub's one-hour TTL.
func (m *Manager) remember(runID int64, token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.minted == nil {
		m.minted = map[int64][]string{}
	}
	m.minted[runID] = append(m.minted[runID], token)
}

// revoke revokes every GitHub token served to a run that has ended, so a
// token a worker leaked stops working with its run, not an hour later. A
// token whose revocation fails stays listed for the watcher's next pass.
func (m *Manager) revoke(ctx context.Context, runID int64) {
	m.mu.Lock()
	tokens := m.minted[runID]
	delete(m.minted, runID)
	m.mu.Unlock()
	rev := m.Revoke
	if rev == nil {
		rev = func(ctx context.Context, t string) error {
			return github.RevokeToken(ctx, &http.Client{Timeout: 30 * time.Second}, "", t)
		}
	}
	var keep []string
	for _, t := range tokens {
		if err := rev(ctx, t); err != nil {
			m.log().Warn("revoke worker token", "run", runID, "err", err.Error())
			keep = append(keep, t)
		}
	}
	if len(keep) > 0 {
		m.mu.Lock()
		if m.minted == nil {
			m.minted = map[int64][]string{}
		}
		m.minted[runID] = append(m.minted[runID], keep...)
		m.mu.Unlock()
	}
}

// revokeEnded revokes the tokens of every run that is no longer open,
// whichever path ended it: a verdict, the watcher, a cancel, an escalation.
func (m *Manager) revokeEnded(ctx context.Context) {
	m.mu.Lock()
	ids := make([]int64, 0, len(m.minted))
	for id := range m.minted {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		r, err := m.Store.RunByID(ctx, id)
		if err != nil || r.Status == memory.RunLaunching || r.Status == memory.RunRunning {
			continue
		}
		m.revoke(ctx, id)
	}
}

// checkSpend refuses a launch once the month's spend reaches either cap.
// The item escalates with reason "budget": raising a cap is a PR to
// config/chuck.yaml, then Re-queue.
func (m *Manager) checkSpend(ctx context.Context, repoID int64, now time.Time) error {
	rows, err := m.Store.SpendForMonth(ctx, now)
	if err != nil {
		return err
	}
	var total, repo float64
	for _, r := range rows {
		total += r.USD
		if r.RepoID == repoID {
			repo += r.USD
		}
	}
	switch {
	case total >= m.Spend.MonthlyUSD:
		return &engine.Escalation{Reason: fmt.Sprintf("budget: $%.2f spent this month, at the $%.2f cap", total, m.Spend.MonthlyUSD)}
	case repo >= m.Spend.PerRepoMonthlyUSD:
		return &engine.Escalation{Reason: fmt.Sprintf("budget: $%.2f spent on this repo this month, at the $%.2f per-repo cap", repo, m.Spend.PerRepoMonthlyUSD)}
	}
	return nil
}

// prepared is what a launch reads before it records the run.
type prepared struct {
	context loop.Context
	ref     string
	baseRef string // review: the PR's base branch, recorded as runs.base_ref
}

// prepare builds the prompt's Context and the ref the worker checks out.
func (m *Manager) prepare(ctx context.Context, req engine.LaunchRequest, attempt int) (prepared, error) {
	it, cfg := req.Item, req.Config
	p := prepared{context: loop.Context{Repo: req.Repo.Owner + "/" + req.Repo.Name, Attempt: attempt}}
	if it.Kind == memory.KindIssue {
		p.context.Issue = it.Number
	} else {
		p.context.PR, p.context.Issue = it.Number, it.IssueNumber
	}
	base := cfg.DefaultBranch
	if base == "" {
		base = req.Repo.DefaultBranch
	}
	switch req.Stage {
	case config.StageIntake:
		p.ref = base
		// The answers chuck itself wrote to the issue as a person (#134)
		// are the ones intake follows; any other answer heading is body text.
		as, err := m.Store.Answers(ctx, it.ID)
		if err != nil {
			return p, err
		}
		for _, a := range as {
			p.context.Answers = append(p.context.Answers, loop.Answer{Login: a.Login, At: a.CreatedAt, Text: a.Body})
		}
	case config.StageReview, config.StageValidate:
		if it.Kind != memory.KindPR {
			return p, fmt.Errorf("%s runs on a PR, not %s #%d", req.Stage, it.Kind, it.Number)
		}
		pr, err := req.API.PullRequest(ctx, it.Number)
		if err != nil {
			return p, err
		}
		if req.Stage == config.StageReview {
			if pr.State == "open" && req.ReviewHead != "" && req.ReviewHead != pr.Head.SHA {
				return p, &engine.Escalation{Reason: "head moved before review launch; waiting for the current push", MovedHead: pr.Head.SHA}
			}
			if pr.State == "open" && req.ReviewBase != "" && req.ReviewBase != pr.Base.Ref {
				return p, &engine.Escalation{Reason: "base changed before review launch; mark ready when done", Retargeted: true}
			}
			if pr.State != "open" || pr.Draft {
				return p, &engine.Escalation{Reason: "review launch: PR is no longer ready on the accepted head and base"}
			}
			// A branch can move again between this read and worker checkout.
			p.ref, p.baseRef = pr.Head.SHA, pr.Base.Ref
			p.context.SHA, p.context.BaseRef = p.ref, p.baseRef
			// The test-name rule is relaxed only for an issue chuck never
			// approved (self-started, #89), decided from chuck's own record: an
			// approved issue's body can be edited by a builder, so its missing
			// criteria never switch the rule off.
			if it.IssueNumber > 0 {
				self, err := m.selfStarted(ctx, req.Repo.ID, it.IssueNumber)
				if err != nil {
					return p, err
				}
				if self {
					is, err := req.API.GetIssue(ctx, it.IssueNumber)
					if err != nil {
						return p, err
					}
					p.context.NoCriteria = len(loop.IssueCriteria(is.Body)) == 0
				}
			}
		}
		if it.IssueNumber > 0 {
			is, err := m.Store.ItemByNumber(ctx, req.Repo.ID, memory.KindIssue, it.IssueNumber)
			switch {
			case err == nil && is.Approved:
				p.context.Approved = &is.Criteria
			case err != nil && !errors.Is(err, memory.ErrNotFound):
				return p, err
			}
		}
		if req.Stage == config.StageValidate {
			if !pr.Merged || pr.MergeSHA == "" {
				return p, fmt.Errorf("validate: PR #%d has no merge commit", it.Number)
			}
			p.ref, p.context.SHA = pr.MergeSHA, pr.MergeSHA
			p.context.DevURL = cfg.Deploy.DevURL
			p.context.Setup, p.context.E2ECommand = cfg.Validate.Setup, cfg.Validate.E2ECommand
			p.context.Smoke = cfg.Validate.Smoke
		}
	default:
		return p, fmt.Errorf("no stage %q", req.Stage)
	}
	if p.ref == "" {
		return p, fmt.Errorf("%s: no ref to check out", req.Stage)
	}
	return p, nil
}

// selfStarted says whether chuck's own record has the issue created
// directly in in-pr, as a self_start builder's PR does (#89), rather than
// reaching it through intake and approval.
func (m *Manager) selfStarted(ctx context.Context, repoID int64, issue int) (bool, error) {
	is, err := m.Store.ItemByNumber(ctx, repoID, memory.KindIssue, issue)
	if errors.Is(err, memory.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	trs, err := m.Store.Transitions(ctx, is.ID)
	if err != nil || len(trs) == 0 {
		return false, err
	}
	return trs[0].From == "" && trs[0].To == string(loop.StateInPR), nil
}
