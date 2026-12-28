package web

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// heldPR puts PR 47 in demos, held for a person, with builder (none if "").
func (f *pagesFixture) heldPR(builder string) {
	f.t.Helper()
	if _, err := f.store.Commit(context.Background(), f.clock(), memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindPR,
		Number: 47, IssueNumber: 20, Title: "REST API"}, Builder: builder, To: "awaiting-merge", Reason: holdPrefix + "risk paths AGENTS.md",
		InputKind: "verdict", Actor: "chuck"}); err != nil {
		f.t.Fatal(err)
	}
}

// pressSendBack sends feedback on #n from the inbox, like pressAnswer.
func (f *pagesFixture) pressSendBack(n int, text string) (*http.Cookie, string, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/"+itoa(int64(n))+"/sendback", f.form("feedback", text, "back", "home"))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		return nil, "", "", rec.Header().Get("Location")
	}
	return cookieNamed(rec, stepUpCookie), loc.Query().Get("state"), loc.Query().Get("code_challenge"), ""
}

func TestFeedbackIsThePersonsCommentThenBackToTheBuilder(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.heldPR("tinker")
	body := f.needsYou()
	for _, want := range []string{"Send it back with feedback", `action="/r/showmethebots/demos/i/47/sendback"`, `name="feedback"`,
		"Send back to tinker", "your feedback is posted on PR 47 as you and tinker fixes it. Nothing merges."} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %q", want)
		}
	}
	sc, state, challenge, _ := f.pressSendBack(47, "  Keep the old route too.\r\nName it v1.  ")
	if sc == nil {
		t.Fatal("the feedback did not go to GitHub's sign-in")
	}
	if len(act.calls()) != 0 || len(f.edits()) != 0 {
		t.Fatal("the press acted before the sign-in came back")
	}
	f.gh.issue("code-fb", challenge, humanID)
	rec := f.callback(state, "code-fb", sc, f.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Header().Get("Location"), f.log)
	}
	path := "/repos/showmethebots/demos/issues/47/comments"
	if got := f.edits(); !slices.Equal(got, []string{"user-code-fb " + path}) {
		t.Fatalf("edits %v", got)
	}
	f.gh.mu.Lock()
	got := f.gh.bodies[path]
	f.gh.mu.Unlock()
	if want := "### Changes requested by ucode-1 (chuck dashboard)\n\nKeep the old route too.\nName it v1.\n"; got != want {
		t.Fatalf("comment %q\nwant %q", got, want)
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-fb"}) {
		t.Fatalf("revoked %v", got)
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 47 || calls[0].in.Action != loop.ActionSendBack || calls[0].in.ActorID != humanID || len(f.labels()) != 0 {
		t.Fatalf("calls %+v, labels %v", calls, f.labels())
	}
	if strings.Contains(f.log.String(), "Keep the old route") {
		t.Error("the feedback's text reached the log")
	}
}

func TestFeedbackOnAPRThatMovedOnIsNotPosted(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.heldPR("tinker")
	sc, state, challenge, _ := f.pressSendBack(47, "change it")
	it, err := f.store.ItemByNumber(context.Background(), f.repoID("demos"), memory.KindPR, 47)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(context.Background(), f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-merge", To: "merging",
		InputKind: "dashboard", Actor: "cwinters8"}); err != nil {
		t.Fatal(err)
	}
	f.gh.issue("code-mv", challenge, humanID)
	rec := f.callback(state, "code-mv", sc, f.cookie)
	if loc := rec.Header().Get("Location"); loc != "/?answer=feedback-moved" {
		t.Fatalf("callback location %q", loc)
	}
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("feedback was posted on a PR that moved on")
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-mv"}) {
		t.Fatalf("revoked %v", got)
	}
	if !strings.Contains(f.get("/?answer=feedback-moved").Body.String(), "The PR moved on while you signed in") {
		t.Error("no notice after feedback on a PR that moved on")
	}
}

func TestFeedbackGitHubRefusesChangesNothing(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.heldPR("tinker")
	f.gh.mu.Lock()
	f.gh.editStatus = http.StatusForbidden
	f.gh.mu.Unlock()
	sc, state, challenge, _ := f.pressSendBack(47, "change it")
	f.gh.issue("code-no", challenge, humanID)
	if loc := f.callback(state, "code-no", sc, f.cookie).Header().Get("Location"); loc != "/?answer=feedback-failed" {
		t.Fatalf("callback location %q", loc)
	}
	if len(act.calls()) != 0 {
		t.Fatal("the PR went back though GitHub refused the comment")
	}
	// Someone else's sign-in posts nothing.
	f.gh.mu.Lock()
	f.gh.editStatus = 0
	f.gh.mu.Unlock()
	sc, state, challenge, _ = f.pressSendBack(47, "change it")
	f.gh.issue("code-other", challenge, humanID+1)
	f.callback(state, "code-other", sc, f.cookie)
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("feedback was posted with someone else's sign-in")
	}
}

func TestFeedbackRefusals(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.heldPR("")
	if body := f.needsYou(); strings.Contains(body, "/i/47/sendback") {
		t.Error("a held PR with no builder offers Send back")
	}
	for _, tc := range []struct {
		name, path, text string
		code             int
		loc              string
	}{
		{"no builder", "/r/showmethebots/demos/i/47/sendback", "x", http.StatusSeeOther, "/?refused=1"},
		{"an issue", "/r/showmethebots/demos/i/7/sendback", "x", http.StatusSeeOther, "/?refused=1"},
		{"a PR in review", "/r/showmethebots/demos/i/6/sendback", "x", http.StatusSeeOther, "/?refused=1"},
		{"empty feedback", "/r/showmethebots/demos/i/47/sendback", "   ", http.StatusBadRequest, ""},
		{"long feedback", "/r/showmethebots/demos/i/47/sendback", strings.Repeat("é", maxAnswer+1), http.StatusBadRequest, ""},
	} {
		rec := f.postForm(tc.path, f.form("feedback", tc.text, "back", "home"))
		if rec.Code != tc.code || !sameLoc(rec.Header().Get("Location"), tc.loc) {
			t.Errorf("%s: %d %q", tc.name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if len(f.edits()) != 0 {
		t.Error("a refused press reached GitHub")
	}
	// The generic action route never sends a PR back without feedback.
	if rec := f.postForm("/r/showmethebots/demos/i/47/act", f.form("action", "send_back", "back", "home")); rec.Code != http.StatusBadRequest {
		t.Errorf("send_back through /act: %d", rec.Code)
	}
}
