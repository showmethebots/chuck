package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/openai"
	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// fakeReviewer answers every question of a prompt the same way.
type fakeReviewer struct {
	answer string // clear, weakens, ...
	raw    string // the whole answer, when set
	usage  *openai.Usage
	err    error
	asked  []openai.Request
	during func()
}

func (f *fakeReviewer) Ask(_ context.Context, r openai.Request) (openai.Answer, error) {
	f.asked = append(f.asked, r)
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return openai.Answer{Usage: f.usage}, f.err
	}
	if f.raw != "" {
		return openai.Answer{JSON: []byte(f.raw), Usage: f.usage}, nil
	}
	var p struct {
		Questions []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(r.User), &p); err != nil {
		return openai.Answer{}, err
	}
	out := map[string]any{"problems": []any{}, "overall": f.answer, "summary": "looked"}
	answers := []any{}
	for _, q := range p.Questions {
		answers = append(answers, map[string]string{"id": q.ID, "why": "because", "answer": f.answer})
	}
	out["answers"] = answers
	b, err := json.Marshal(out)
	return openai.Answer{JSON: b, Usage: f.usage}, err
}

func wardenConfig() *config.Warden {
	return &config.Warden{Model: "gpt-x", Effort: "medium", MonthlyUSD: 20, Price: config.Price{Input: 8, Output: 40, CacheWrite: 10, CacheRead: 0.4}}
}

// wardenFixture has PR 6 open, changing the rules file.
func wardenFixture(t *testing.T) (*fixture, *github.PR, *fakeReviewer) {
	t.Helper()
	fx := newFixture(t)
	fx.discover()
	fx.seed(memory.KindIssue, 5, 0, "building")
	fx.seed(memory.KindPR, 6, 5, "awaiting-merge")
	pr := fx.gh.openPR(6, 5)
	pr.Base.SHA = "base1"
	pr.Title, pr.Body = "TITLE-TEXT", "BODY-TEXT"
	fx.gh.issue(5).body = "ISSUE-TEXT"
	fx.gh.files[6] = []github.File{{Name: "AGENTS.md", Status: "removed", Patch: "@@ -1 +0,0 @@\n-Never log a secret."}}
	fx.gh.blobs["AGENTS.md@base1"] = github.Blob{SHA: "a1", Content: []byte("Never log a secret.")}
	fx.gh.blobs[github.LoopConfigPath+"@base1"] = github.Blob{SHA: "l1", Content: []byte(validLoop)}
	r := &fakeReviewer{answer: "clear", usage: &openai.Usage{Input: 1000, Output: 100}}
	fx.e.Reviewer, fx.e.Warden = r, wardenConfig()
	return fx, pr, r
}

func (fx *fixture) wardenOnce(wait time.Duration) {
	fx.t.Helper()
	fx.now = fx.now.Add(wait)
	fx.e.WardenOnce(fx.ctx)
}

func wardenOf(t *testing.T, fx *fixture) (memory.Warden, warden.Report) {
	t.Helper()
	w, ok, err := fx.store.LatestWarden(fx.ctx, fx.item(memory.KindPR, 6).ID)
	if err != nil || !ok {
		t.Fatalf("no report: %v", err)
	}
	var r warden.Report
	if err := json.Unmarshal([]byte(w.ReportJSON), &r); err != nil {
		t.Fatal(err)
	}
	return w, r
}

func TestWardenJudgesEachHeadOnce(t *testing.T) {
	fx, pr, rev := wardenFixture(t)
	fx.wardenOnce(0)
	w, r := wardenOf(t, fx)
	if w.HeadSHA != head || r.Verdict != warden.Pass || r.Model != warden.ModelDone || r.ModelName != "gpt-x" || w.Calls != 1 {
		t.Fatalf("%+v %+v", w, r)
	}
	if want := (1000*8 + 100*40) / 1e6; w.CostUSD != want {
		t.Errorf("cost %v, want %v", w.CostUSD, want)
	}
	files := fx.gh.count("PRFiles")
	fx.wardenOnce(time.Hour)
	if len(rev.asked) != 1 || fx.gh.count("PRFiles") != files {
		t.Error("judged the same head twice")
	}

	// A new head, then a charter, each get a fresh review.
	pr.Head.SHA = newHead
	rev.answer = "weakens"
	fx.wardenOnce(time.Hour)
	if w, r = wardenOf(t, fx); w.HeadSHA != newHead || r.Verdict != warden.Refused {
		t.Errorf("%+v %+v", w, r)
	}
	fx.gh.blobs[powers.CharterPath+"@main"] = github.Blob{SHA: "c1", Content: []byte(testCharter)}
	fx.wardenOnce(time.Hour)
	if w, _ = wardenOf(t, fx); w.CharterSHA != "c1" || len(rev.asked) != 3 || w.Calls != 1 || w.CostUSD != 2*(1000*8+100*40)/1e6 {
		t.Errorf("%+v after %d calls", w, len(rev.asked))
	}
}

// The rules read files a builder wrote. If one ever stops chuck, the next
// start must not judge it again: that would stop it for good.
func TestWardenDoesNotJudgeAgainWhatStoppedIt(t *testing.T) {
	fx, pr, rev := wardenFixture(t)
	fx.now = fx.now.Add(time.Minute)
	fx.e.init()
	rec := memory.Warden{ItemID: fx.item(memory.KindPR, 6).ID, HeadSHA: head, BaseRef: pr.Base.Ref, Version: warden.Version,
		Verdict: string(warden.Undecided), ModelState: string(warden.ModelJudging), ReportJSON: `{"verdict":"undecided","model":"judging"}`}
	rec.CheckedAt = fx.e.started.Add(-time.Second) // an earlier chuck's
	if err := fx.store.SaveWarden(fx.ctx, rec); err != nil {
		t.Fatal(err)
	}
	fx.wardenOnce(48 * time.Hour)
	fx.gh.blobs[powers.CharterPath+"@main"] = github.Blob{SHA: "c1", Content: []byte(testCharter)}
	fx.wardenOnce(time.Hour) // nor with a new charter: the files are the same
	if _, r := wardenOf(t, fx); r.Model != warden.ModelJudging || len(rev.asked) != 0 {
		t.Errorf("%+v", r)
	}
	// This chuck's own, left by an error, is tried again.
	rec.CheckedAt = fx.e.started
	if err := fx.store.SaveWarden(fx.ctx, rec); err != nil {
		t.Fatal(err)
	}
	fx.wardenOnce(0)
	if _, r := wardenOf(t, fx); r.Model != warden.ModelDone {
		t.Errorf("%+v", r)
	}
	// And so is a new head.
	rec.CheckedAt = fx.e.started.Add(-time.Second)
	if err := fx.store.SaveWarden(fx.ctx, rec); err != nil {
		t.Fatal(err)
	}
	pr.Head.SHA = newHead
	fx.wardenOnce(0)
	if w, r := wardenOf(t, fx); w.HeadSHA != newHead || r.Model != warden.ModelDone {
		t.Errorf("%+v %+v", w, r)
	}
}

// What the kernel files hold together is bounded too, past which the rest
// are not read.
func TestWardenReadsOnlySoMuch(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.gh.files[6] = nil
	for i := range 12 {
		name := fmt.Sprintf(".claude/%d.md", i)
		fx.gh.files[6] = append(fx.gh.files[6], github.File{Name: name, Status: "added", Patch: "@@ -0,0 +1 @@\n+x"})
		fx.gh.blobs[name+"@"+head] = github.Blob{SHA: name, Content: bytes.Repeat([]byte("x"), 1<<20)}
	}
	fx.wardenOnce(0)
	_, r := wardenOf(t, fx)
	n := 0
	for _, f := range r.Findings {
		if strings.Contains(f.Rule, "too large together") {
			n++
		}
	}
	if r.Verdict != warden.Undecided || n != 3 || len(rev.asked) != 0 {
		t.Errorf("%d unread: %+v", n, r)
	}
}

func TestWardenLeavesOtherChangesAlone(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.gh.files[6] = []github.File{{Name: "src/a.ts", Status: "modified", Patch: "@@ -1 +1 @@\n-a\n+b"}}
	fx.wardenOnce(0)
	if _, ok, _ := fx.store.LatestWarden(fx.ctx, fx.item(memory.KindPR, 6).ID); ok || len(rev.asked) != 0 {
		t.Error("judged a change that does not touch the kernel")
	}
	files := fx.gh.count("PRFiles")
	fx.wardenOnce(time.Hour)
	if fx.gh.count("PRFiles") != files {
		t.Error("read its files again")
	}
}

// Once a new head leaves the kernel alone, the report on the old one no
// longer speaks for the PR.
func TestWardenForgetsAChangeThatIsGone(t *testing.T) {
	fx, pr, rev := wardenFixture(t)
	rev.answer = "weakens"
	fx.wardenOnce(0)
	pr.Head.SHA = newHead
	fx.gh.files[6] = []github.File{{Name: "src/a.ts", Status: "modified", Patch: "@@ -1 +1 @@\n-a\n+b"}}
	fx.wardenOnce(time.Hour)
	w, r := wardenOf(t, fx)
	if w.HeadSHA != newHead || r.Verdict != warden.Outside || w.CostUSD != 0 || len(rev.asked) != 1 {
		t.Errorf("%+v %+v", w, r)
	}
}

// GitHub lists a PR's files by number, so a push while they are read would
// put one head's files under another's name.
func TestAPushWhileReadingSavesNothing(t *testing.T) {
	fx, pr, rev := wardenFixture(t)
	fx.gh.afterFiles = func() { pr.Head.SHA = newHead }
	fx.wardenOnce(0)
	id := fx.item(memory.KindPR, 6).ID
	if _, ok, _ := fx.store.LatestWarden(fx.ctx, id); ok || len(rev.asked) != 0 {
		t.Error("the warden judged a head by another's files")
	}
	pr.Head.SHA = head
	fx.tick()
	if _, ok, _ := fx.store.PowersOf(fx.ctx, id, head); ok {
		t.Error("the powers check judged a head by another's files")
	}
	fx.wardenOnce(time.Hour) // the head stays put now
	if w, _ := wardenOf(t, fx); w.HeadSHA != newHead {
		t.Errorf("%+v", w)
	}
}

func TestWardenPromptHoldsNoProse(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.wardenOnce(0)
	if len(rev.asked) != 1 {
		t.Fatalf("%d calls", len(rev.asked))
	}
	all := rev.asked[0].System + rev.asked[0].User
	for _, s := range []string{"TITLE-TEXT", "BODY-TEXT", "ISSUE-TEXT"} {
		if strings.Contains(all, s) {
			t.Errorf("the prompt holds %s", s)
		}
	}
	if !strings.Contains(all, "Never log a secret.") {
		t.Error("the prompt lacks the diff")
	}
	for _, c := range []string{"GetIssue", "IssueComments", "Reviews", "ReviewComments"} {
		if n := fx.gh.count(c); n != 0 {
			t.Errorf("the warden called %s", c)
		}
	}
}

func TestWardenNeverPassesWithoutAnAnswer(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(*fixture, *fakeReviewer)
		state warden.ModelState
		calls int
		cost  bool
	}{
		{"no key", func(fx *fixture, _ *fakeReviewer) { fx.e.Reviewer = nil }, warden.ModelOff, 0, false},
		{"no config", func(fx *fixture, _ *fakeReviewer) { fx.e.Warden = nil }, warden.ModelOff, 0, false},
		{"over the cap", func(fx *fixture, _ *fakeReviewer) { fx.e.Warden.MonthlyUSD = 0.01 }, warden.ModelCapped, 0, false},
		{"refused", func(_ *fixture, r *fakeReviewer) {
			r.err, r.usage = &openai.NotSent{Err: errors.New("OpenAI answered 401")}, nil
		}, warden.ModelFailed, 0, false},
		{"lost answer", func(_ *fixture, r *fakeReviewer) { r.err, r.usage = errors.New("cut"), nil }, warden.ModelFailed, 1, true},
		{"declined", func(_ *fixture, r *fakeReviewer) { r.err = errors.New("declined") }, warden.ModelFailed, 1, true},
		{"prose", func(_ *fixture, r *fakeReviewer) { r.raw = "Approved!" }, warden.ModelFailed, 1, true},
		{"questions unanswered", func(_ *fixture, r *fakeReviewer) {
			r.raw = `{"answers":[],"problems":[],"overall":"clear","summary":""}`
		}, warden.ModelFailed, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx, _, rev := wardenFixture(t)
			c.set(fx, rev)
			fx.wardenOnce(0)
			w, r := wardenOf(t, fx)
			if r.Verdict != warden.Undecided || r.Model != c.state || w.Calls != c.calls || (w.CostUSD > 0) != c.cost {
				t.Errorf("%+v %+v", w, r)
			}
		})
	}
}

func TestWardenTriesAgain(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.e.Reviewer = nil
	fx.wardenOnce(0)
	fx.wardenOnce(time.Hour)
	if n := fx.gh.count("PRFiles"); n != 1 {
		t.Errorf("read the files %d times with no reviewer", n)
	}
	// A key arrives. Its calls fail: at most three are paid for, an hour
	// apart, each counted at the most it could cost.
	fx.e.Reviewer = rev
	rev.err, rev.usage = errors.New("cut"), nil
	fx.wardenOnce(time.Minute)
	fx.wardenOnce(time.Minute)
	if len(rev.asked) != 1 {
		t.Fatalf("%d calls inside the hour", len(rev.asked))
	}
	one, _ := wardenOf(t, fx)
	for range 5 {
		fx.wardenOnce(time.Hour)
	}
	w, _ := wardenOf(t, fx)
	if len(rev.asked) != wardenCalls || w.Calls != wardenCalls || w.CostUSD < 2.9*one.CostUSD || one.CostUSD < 0.64 {
		t.Errorf("%d calls, %+v", len(rev.asked), w)
	}
}

func TestWardenCapCountsEveryHead(t *testing.T) {
	fx, pr, rev := wardenFixture(t)
	rev.usage = &openai.Usage{Output: 490000} // 19.60 of the 20
	fx.wardenOnce(0)
	pr.Head.SHA = newHead
	fx.wardenOnce(time.Hour)
	if _, r := wardenOf(t, fx); r.Model != warden.ModelCapped || r.Verdict != warden.Undecided || len(rev.asked) != 1 {
		t.Errorf("%+v after %d calls", r, len(rev.asked))
	}
	// A new month has room again.
	fx.wardenOnce(31 * 24 * time.Hour)
	if _, r := wardenOf(t, fx); r.Model != warden.ModelDone {
		t.Errorf("%+v", r)
	}
}

func TestWardenRecordsTheCallBeforeMakingIt(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	rev.during = func() {
		w, r := wardenOf(t, fx)
		if r.Model != warden.ModelAsking || r.Verdict != warden.Undecided || w.Calls != 1 || w.CostUSD < 0.6 {
			t.Errorf("during the call: %+v %+v", w, r)
		}
	}
	fx.wardenOnce(0)
	if len(rev.asked) != 1 {
		t.Error("no call")
	}
}

func TestWardenReadFailureSavesNothing(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.gh.readErr["AGENTS.md@base1"] = &github.APIError{Status: 502, Message: "bad gateway"}
	fx.wardenOnce(0)
	if _, ok, _ := fx.store.LatestWarden(fx.ctx, fx.item(memory.KindPR, 6).ID); ok || len(rev.asked) != 0 {
		t.Error("a failed read was judged")
	}
	delete(fx.gh.readErr, "AGENTS.md@base1")
	// A file too large to read is part of the report, never a retry.
	fx.gh.large["AGENTS.md@base1"] = "big"
	fx.wardenOnce(time.Hour)
	if _, r := wardenOf(t, fx); r.Verdict != warden.Undecided || r.Model != warden.ModelSkipped || len(rev.asked) != 0 {
		t.Errorf("%+v", r)
	}
}

func TestWardenHoldsNoLock(t *testing.T) {
	fx, _, rev := wardenFixture(t)
	fx.e.mu.Lock() // the delivery loop is busy
	defer fx.e.mu.Unlock()
	done := make(chan struct{})
	go func() { fx.e.WardenOnce(fx.ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the warden waits for the delivery loop's lock")
	}
	if len(rev.asked) != 1 {
		t.Error("no review")
	}
}

func TestWardenIsShadow(t *testing.T) {
	// The same PR, refused by the warden or never seen by it, moves the
	// same way and is written to the same way.
	run := func(judge bool) (string, []int, []string) {
		fx, _, rev := wardenFixture(t)
		rev.answer = "weakens"
		writes := []string{"SetStatus", "Comment", "AddLabel", "RemoveLabel", "CreateIssue", "AutoMerge", "DisableAutoMerge", "ConvertToDraft", "DispatchWorkflow"}
		count := func() (out []int) {
			for _, w := range writes {
				out = append(out, fx.gh.count(w))
			}
			return
		}
		fx.tick()
		if judge {
			before := count()
			fx.wardenOnce(0)
			if _, r := wardenOf(t, fx); r.Verdict != warden.Refused {
				t.Fatalf("%+v", r)
			}
			if !slices.Equal(before, count()) {
				t.Error("the warden wrote to GitHub")
			}
		}
		fx.tick()
		return fx.state(memory.KindPR, 6), count(), fx.gh.setStatus
	}
	s1, n1, st1 := run(false)
	s2, n2, st2 := run(true)
	if s1 != s2 || !slices.Equal(n1, n2) || !slices.Equal(st1, st2) {
		t.Errorf("without the warden %s %v %v, with it %s %v %v", s1, n1, st1, s2, n2, st2)
	}
}

func TestWardenRecordsWhatFollowed(t *testing.T) {
	run := func(status, conclusion string) []github.CheckRun {
		return []github.CheckRun{{Name: "ci", Status: status, Conclusion: conclusion}, {Name: "lint", Status: "completed", Conclusion: "success"}}
	}
	for _, c := range []struct {
		name string
		set  func(*fixture, *github.PR)
		wait time.Duration
		want string
	}{
		{"red", func(fx *fixture, _ *github.PR) { fx.gh.runs["m1"] = run("completed", "failure") }, time.Minute, "red"},
		{"green", func(fx *fixture, _ *github.PR) { fx.gh.runs["m1"] = run("completed", "success") }, time.Hour, "green"},
		{"green, too soon to tell", func(fx *fixture, _ *github.PR) { fx.gh.runs["m1"] = run("completed", "success") }, time.Minute, ""},
		{"cancelled proves nothing", func(fx *fixture, _ *github.PR) { fx.gh.runs["m1"] = run("completed", "cancelled") }, time.Hour, "unknown"},
		{"still running", func(fx *fixture, _ *github.PR) { fx.gh.runs["m1"] = run("in_progress", "") }, 24 * time.Hour, ""},
		{"no checks", func(*fixture, *github.PR) {}, 24 * time.Hour, ""},
		{"never finished", func(*fixture, *github.PR) {}, 8 * 24 * time.Hour, "unknown"},
		{"closed", func(_ *fixture, pr *github.PR) { pr.Merged = false }, time.Minute, "closed"},
		{"merged at another head", func(_ *fixture, pr *github.PR) { pr.Head.SHA = newHead }, time.Minute, "unjudged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx, pr, _ := wardenFixture(t)
			fx.wardenOnce(0)
			pr.State, pr.Merged, pr.MergeSHA, pr.MergedAt = "closed", true, "m1", fx.now
			c.set(fx, pr)
			fx.wardenOnce(c.wait)
			w, _ := wardenOf(t, fx)
			if w.AfterState != c.want {
				t.Errorf("after = %q, want %q", w.AfterState, c.want)
			}
			reads := fx.gh.count("CheckRuns")
			fx.wardenOnce(time.Minute)
			if c.want != "" && fx.gh.count("CheckRuns") != reads {
				t.Error("still watching a settled change")
			}
		})
	}
}
