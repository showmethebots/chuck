package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// pressAnswer sends an answer on #n from the inbox and returns the
// step-up cookie and the state and challenge GitHub was sent, or the
// response when it did not go to GitHub.
func (f *pagesFixture) pressAnswer(n int, text string) (*http.Cookie, string, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/"+itoa(int64(n))+"/answer", f.form("answer", text, "back", "home"))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		return nil, "", "", rec.Header().Get("Location")
	}
	return cookieNamed(rec, stepUpCookie), loc.Query().Get("state"), loc.Query().Get("code_challenge"), ""
}

func (f *pagesFixture) edits() []string {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	return append([]string(nil), f.gh.edits...)
}

func TestAnAnswerIsThePersonsEditThenIntakeAgain(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.waiting()
	f.gh.mu.Lock()
	f.gh.bodies = map[string]string{"/repos/showmethebots/demos/issues/9": "The ask.\n\n## Acceptance criteria\n- [ ] AC-1: x"}
	f.gh.mu.Unlock()

	body := f.needsYou()
	for _, want := range []string{"Answer something else", `action="/r/showmethebots/demos/i/9/answer"`, `name="answer"`, "Send my answer",
		"chuck rewrites the criteria from it and asks you again."} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	sc, state, challenge, _ := f.pressAnswer(9, "  Use the folder name everywhere.\r\nLook back 30 days.  ")
	if sc == nil {
		t.Fatal("the answer did not go to GitHub's sign-in")
	}
	if len(act.calls()) != 0 || len(f.edits()) != 0 {
		t.Fatal("the press acted before the sign-in came back")
	}
	f.gh.issue("code-ans", challenge, humanID)
	rec := f.callback(state, "code-ans", sc, f.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Header().Get("Location"), f.log)
	}
	if got := f.edits(); !slices.Equal(got, []string{"user-code-ans /repos/showmethebots/demos/issues/9"}) {
		t.Fatalf("edits %v", got)
	}
	f.gh.mu.Lock()
	got := f.gh.bodies["/repos/showmethebots/demos/issues/9"]
	f.gh.mu.Unlock()
	want := "The ask.\n\n## Acceptance criteria\n- [ ] AC-1: x\n\n## Answer from ucode-1 (chuck dashboard)\n\nUse the folder name everywhere.\nLook back 30 days.\n"
	if got != want {
		t.Fatalf("body %q\nwant %q", got, want)
	}
	if len(f.labels()) != 0 {
		t.Fatal("an answer added a label")
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-ans"}) {
		t.Fatalf("revoked %v", got)
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 9 || calls[0].in.Action != loop.ActionReintake || calls[0].in.ActorID != humanID {
		t.Fatalf("calls %+v", calls)
	}
	if strings.Contains(f.log.String(), "Use the folder name") {
		t.Error("the answer's text reached the log")
	}
	it, err := f.store.ItemByNumber(context.Background(), f.repoID("demos"), memory.KindIssue, 9)
	if err != nil {
		t.Fatal(err)
	}
	as, err := f.store.Answers(context.Background(), it.ID)
	if err != nil || len(as) != 1 || as[0].Body != "Use the folder name everywhere.\nLook back 30 days." || as[0].UserID != humanID {
		t.Fatalf("recorded answers %+v, %v", as, err)
	}
}

func TestAnAnswerGitHubRefusesChangesNothing(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.waiting()
	f.gh.mu.Lock()
	f.gh.editStatus = http.StatusForbidden
	f.gh.mu.Unlock()
	sc, state, challenge, _ := f.pressAnswer(9, "something else")
	f.gh.issue("code-no", challenge, humanID)
	rec := f.callback(state, "code-no", sc, f.cookie)
	if loc := rec.Header().Get("Location"); loc != "/?answer=failed" {
		t.Fatalf("callback location %q", loc)
	}
	if len(act.calls()) != 0 {
		t.Fatal("intake restarted though GitHub refused the answer")
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-no"}) {
		t.Fatalf("revoked %v", got)
	}
	if !strings.Contains(f.get("/?answer=failed").Body.String(), "GitHub did not take your answer") {
		t.Error("no notice after a refused answer")
	}
}

func TestAnAnswerFromAnotherPersonsSignInIsRefused(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.waiting()
	sc, state, challenge, _ := f.pressAnswer(9, "something else")
	f.gh.issue("code-other", challenge, humanID+1)
	f.callback(state, "code-other", sc, f.cookie)
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("an answer was made with someone else's sign-in")
	}
}

func TestAnswerRefusals(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(nil)
	ctx := context.Background()
	if _, err := f.store.Commit(ctx, f.clock(),
		memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindIssue, Number: 40, Title: "Unclear"},
			To: "needs-human", EscalatedFrom: "intake", InputKind: "verdict", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: f.repoID("other"), Kind: memory.KindIssue, Number: 41, Title: "Watched"},
			To: "awaiting-approval", InputKind: "verdict", Actor: "chuck"},
	); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		path string
		text string
		code int
		loc  string
	}{
		{"queued work", "/r/showmethebots/demos/i/8/answer", "x", http.StatusSeeOther, "/?refused=1"},
		{"a plan with a part approved", "/r/showmethebots/demos/i/30/answer", "x", http.StatusSeeOther, "/?refused=1"},
		{"stuck outside intake", "/r/showmethebots/demos/i/7/answer", "x", http.StatusSeeOther, "/?refused=1"},
		{"a PR", "/r/showmethebots/demos/i/6/answer", "x", http.StatusSeeOther, "/?refused=1"},
		{"a read-only repo", "/r/showmethebots/other/i/41/answer", "x", http.StatusSeeOther, "/?refused=1"},
		{"an empty answer", "/r/showmethebots/demos/i/31/answer", "   ", http.StatusBadRequest, ""},
		{"a long answer", "/r/showmethebots/demos/i/31/answer", strings.Repeat("é", maxAnswer+1), http.StatusBadRequest, ""},
	} {
		rec := f.postForm(c.path, f.form("answer", c.text, "back", "home"))
		if rec.Code != c.code || !sameLoc(rec.Header().Get("Location"), c.loc) {
			t.Errorf("%s: %d %q", c.name, rec.Code, rec.Header().Get("Location"))
		}
	}
	// The notice says why, and that the answer was not kept.
	for path, why := range map[string]string{
		"/r/showmethebots/demos/i/30/answer": "a part of this plan is already past approval",
		"/r/showmethebots/demos/i/8/answer":  "#8 is ready now and is not waiting for an answer",
		"/r/showmethebots/other/i/41/answer": "loop is off for showmethebots/other",
	} {
		loc := f.postForm(path, f.form("answer", "x", "back", "home")).Header().Get("Location")
		if b := f.get(loc).Body.String(); !strings.Contains(b, why) || (!strings.Contains(path, "other") && !strings.Contains(b, "did not keep it")) {
			t.Errorf("%s: notice does not say %q", path, why)
		}
	}
	// A part of a plan and an issue intake asked about both take one; the
	// latter goes back through Re-queue.
	if sc, _, _, loc := f.pressAnswer(31, "x"); sc == nil {
		t.Errorf("a plan's part: %q", loc)
	}
	if sc, _, _, loc := f.pressAnswer(40, "x"); sc == nil {
		t.Errorf("intake's question: %q", loc)
	}
	body := f.needsYou()
	if strings.Contains(body, `/i/30/answer`) || strings.Contains(body, `/i/7/answer`) {
		t.Error("the inbox offers an answer where one is refused")
	}
	if !strings.Contains(body, `/i/40/answer`) {
		t.Error("intake's question has no answer box")
	}
	// With no part past approval, the plan's parent takes feedback on the
	// whole plan (#169).
	part, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, 32)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: part.ID, From: "ready", To: "awaiting-approval",
		InputKind: "dashboard", Actor: "ucode-1"}); err != nil {
		t.Fatal(err)
	}
	if sc, _, _, loc := f.pressAnswer(30, "x"); sc == nil {
		t.Errorf("a plan's parent: %q", loc)
	}
	body = f.needsYou()
	for _, want := range []string{`action="/r/showmethebots/demos/i/30/answer"`, "Send feedback on the plan", "Send my feedback",
		"your feedback is added to #30 as you. chuck rewrites the plan and its parts from it and asks you again. Nothing is approved."} {
		if !strings.Contains(body, want) {
			t.Errorf("the plan card: missing %q", want)
		}
	}
}

// TestAPlanBeingWrittenAgainAsksNothing: once feedback sends a plan back
// to intake (#169), its parts ask nothing until intake answers, though the
// new run has no split of its own yet.
func TestAPlanBeingWrittenAgainAsksNothing(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(nil)
	ctx := context.Background()
	at := f.clock().Add(-time.Minute)
	parent, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, 30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(ctx, at, memory.Change{ItemID: parent.ID, From: "awaiting-approval", To: "intake",
		Reason: "answered by ucode-1; intake reads the issue again", InputKind: "dashboard", Actor: "ucode-1"}); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		body := f.needsYou()
		for _, n := range []string{"31", "33"} {
			if strings.Contains(body, "/i/"+n+"/act") || strings.Contains(body, "/i/"+n+"/answer") {
				t.Errorf("%s: the inbox asks about #%s", when, n)
			}
		}
		if strings.Contains(body, "Approve all") {
			t.Errorf("%s: the inbox offers Approve all", when)
		}
		repo := f.get("/r/showmethebots/demos").Body.String()
		if strings.Contains(repo, "/i/31/act") || strings.Contains(repo, "/i/33/act") || strings.Contains(repo, "Approve all") {
			t.Errorf("%s: the repo page offers to approve a part", when)
		}
		rec := f.postForm("/r/showmethebots/demos/i/31/act", f.form("action", "approve"))
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !refusedTo(loc, "/r/showmethebots/demos/i/31") {
			t.Errorf("%s: approving a part: %d %q", when, rec.Code, loc)
		}
		rec = f.postForm("/r/showmethebots/demos/i/30/act", f.form("action", "approve_all", "numbers", "33,31"))
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || !strings.Contains(loc, "?refused=") {
			t.Errorf("%s: Approve all: %d %q", when, rec.Code, loc)
		}
		if sc, _, _, _ := f.pressAnswer(31, "x"); sc != nil {
			t.Errorf("%s: a part took an answer", when)
		}
	}
	// Before its new run exists (a run not launched yet, or one that
	// failed to launch), the old split is no longer in force.
	check("before intake's run")
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: parent.ID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("again"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	check("while intake reads it")
	// Intake asks questions about the plan: still nothing of it is asked.
	b, err := json.Marshal(loop.IntakeVerdict{Outcome: "needs_clarification", Questions: []string{"Which first?"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(b)}, at); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(ctx, at, memory.Change{ItemID: parent.ID, From: "intake", To: "needs-human", EscalatedFrom: "intake",
		Reason: "intake needs clarification: Which first?", InputKind: "verdict", InputRef: fmt.Sprint(run.ID), Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	check("while intake asks about it")
	if !strings.Contains(f.needsYou(), "/i/30/answer") {
		t.Error("intake's questions on the plan have no answer form")
	}
}

func TestAnAnswerToIntakesQuestionsRequeues(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	if _, err := f.store.Commit(context.Background(), f.clock(),
		memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindIssue, Number: 40, Title: "Unclear"},
			To: "needs-human", EscalatedFrom: "intake", InputKind: "verdict", Actor: "chuck"}); err != nil {
		t.Fatal(err)
	}
	sc, state, challenge, _ := f.pressAnswer(40, "Make it blue.")
	f.gh.issue("code-q", challenge, humanID)
	f.callback(state, "code-q", sc, f.cookie)
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 40 || calls[0].in.Action != loop.ActionRequeue {
		t.Fatalf("calls %+v", calls)
	}
}

func TestAnAnswerWhoseIssueMovedOnInTheSignInIsNotMade(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.waiting()
	sc, state, challenge, _ := f.pressAnswer(9, "something else")
	if sc == nil {
		t.Fatal("the answer did not go to GitHub's sign-in")
	}
	// Approved from another tab while the person was on GitHub's page.
	ctx := context.Background()
	it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, 9)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-approval", To: "ready",
		InputKind: "dashboard", Actor: "someone"}); err != nil {
		t.Fatal(err)
	}
	f.gh.issue("code-late", challenge, humanID)
	rec := f.callback(state, "code-late", sc, f.cookie)
	if loc := rec.Header().Get("Location"); loc != "/?answer=moved" {
		t.Fatalf("callback location %q\n%s", loc, f.log)
	}
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("an answer was written to an issue that had moved on")
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-late"}) {
		t.Fatalf("revoked %v", got)
	}
	if !strings.Contains(f.get("/?answer=moved").Body.String(), "moved on while you signed in") {
		t.Error("no notice after an answer that was not made")
	}
}

func TestAnAnswerTheTableRefusesSaysSo(t *testing.T) {
	f, act := newActionsFixture(t)
	act.refuse = true
	f.seed()
	f.waiting()
	sc, state, challenge, _ := f.pressAnswer(9, "something else")
	f.gh.issue("code-ref", challenge, humanID)
	rec := f.callback(state, "code-ref", sc, f.cookie)
	if loc := rec.Header().Get("Location"); loc != "/?answer=unread" {
		t.Fatalf("callback location %q", loc)
	}
	if len(f.edits()) != 1 || len(act.calls()) != 1 {
		t.Fatalf("edits %v, calls %v", f.edits(), act.calls())
	}
	if !strings.Contains(f.get("/r/showmethebots/demos/i/9?answer=unread").Body.String(), "chuck did not send it back to intake") {
		t.Error("no notice after a refused reintake")
	}
}
