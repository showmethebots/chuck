package web

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// heldReviewed puts PR 47 in demos, held for a person, with a clean review
// of sha.
func (f *pagesFixture) heldReviewed(sha string) {
	f.t.Helper()
	f.heldPR("tinker")
	f.reviewed(47, sha)
	f.githubHead(47, sha)
}

// githubHead is PR n's head as GitHub answers a read of it.
func (f *pagesFixture) githubHead(n int, sha string) {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	if f.gh.heads == nil {
		f.gh.heads = map[string]string{}
	}
	f.gh.heads["/repos/showmethebots/demos/pulls/"+itoa(int64(n))] = sha
}

// reviewed records a finished review of PR n that saw sha.
func (f *pagesFixture) reviewed(n int, sha string) {
	f.t.Helper()
	ctx := context.Background()
	it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindPR, n)
	if err != nil {
		f.t.Fatal(err)
	}
	at := f.clock().Add(-time.Minute)
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: it.ID, Stage: "review", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "review", Ref: sha, TokenHash: memory.HashToken("t-" + sha), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		f.t.Fatal(err)
	}
	verdict := `{"outcome":"posted","summary":"s","reviewed_sha":"` + sha + `","comment_url":"https://github.com/o/r/pull/47#issuecomment-1","comment_sha256":"` +
		strings.Repeat("a", 64) + `","findings_count":0,"skills_not_run":[]}`
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: verdict}, at); err != nil {
		f.t.Fatal(err)
	}
}

// pressApproveMerge presses Approve merge of sha on #n from the inbox,
// like pressSendBack.
func (f *pagesFixture) pressApproveMerge(n int, sha string) (*http.Cookie, string, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/"+itoa(int64(n))+"/act", f.form("action", "approve_merge", "sha", sha, "back", "home"))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		return nil, "", "", rec.Header().Get("Location")
	}
	return cookieNamed(rec, stepUpCookie), loc.Query().Get("state"), loc.Query().Get("code_challenge"), ""
}

func TestApproveMergeIsThePersonsReviewThenTheMerge(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	sha := strings.Repeat("ab", 20)
	f.heldReviewed(sha)
	sc, state, challenge, loc := f.pressApproveMerge(47, sha)
	if sc == nil {
		t.Fatalf("Approve merge did not go to GitHub's sign-in: %q", loc)
	}
	if len(act.calls()) != 0 || len(f.edits()) != 0 {
		t.Fatal("the press acted before the sign-in came back")
	}
	f.gh.issue("code-am", challenge, humanID)
	rec := f.callback(state, "code-am", sc, f.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Header().Get("Location"), f.log)
	}
	path := "/repos/showmethebots/demos/pulls/47/reviews"
	if got := f.edits(); !slices.Equal(got, []string{"user-code-am " + path}) {
		t.Fatalf("edits %v", got)
	}
	f.gh.mu.Lock()
	got := f.gh.bodies[path]
	f.gh.mu.Unlock()
	if want := sha + " APPROVE " + approveReviewBody; got != want {
		t.Fatalf("review %q\nwant %q", got, want)
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-am"}) {
		t.Fatalf("revoked %v", got)
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 47 || calls[0].kind != memory.KindPR || calls[0].in.Action != loop.ActionApproveMerge ||
		calls[0].in.SHA != sha || calls[0].in.ActorID != humanID {
		t.Fatalf("calls %+v", calls)
	}
}

func TestApproveMergeOnAPRThatMovedOnApprovesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(f *pagesFixture, sha string)
	}{
		{"left the hold", func(f *pagesFixture, _ string) {
			it, err := f.store.ItemByNumber(context.Background(), f.repoID("demos"), memory.KindPR, 47)
			if err != nil {
				f.t.Fatal(err)
			}
			if _, err := f.store.Commit(context.Background(), f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-merge", To: "changes-requested",
				InputKind: "dashboard", Actor: "cwinters8"}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"a newer review", func(f *pagesFixture, _ string) { f.reviewed(47, strings.Repeat("cd", 20)) }},
		// A push chuck has not read yet: its store still says the old head.
		{"a push only GitHub has", func(f *pagesFixture, _ string) { f.githubHead(47, strings.Repeat("ef", 20)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, act := newActionsFixture(t)
			f.seed()
			sha := strings.Repeat("ab", 20)
			f.heldReviewed(sha)
			sc, state, challenge, _ := f.pressApproveMerge(47, sha)
			tc.move(f, sha)
			f.gh.issue("code-mv", challenge, humanID)
			if loc := f.callback(state, "code-mv", sc, f.cookie).Header().Get("Location"); loc != "/?answer=merge-moved" {
				t.Fatalf("callback location %q", loc)
			}
			if len(f.edits()) != 0 || len(act.calls()) != 0 {
				t.Fatal("a PR that moved on was approved")
			}
			if got := f.revoked(); !slices.Equal(got, []string{"user-code-mv"}) {
				t.Fatalf("revoked %v", got)
			}
			if !strings.Contains(f.get("/?answer=merge-moved").Body.String(), "The PR moved on while you signed in, so nothing was approved") {
				t.Error("no notice after approving a PR that moved on")
			}
		})
	}
}

// The review is a human's approval, so its delivery can move the PR to
// merging before the press applies it: that is the press done, not a
// failure.
func TestApproveMergeAlreadyApprovedByTheReviewsDelivery(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	sha := strings.Repeat("ab", 20)
	f.heldReviewed(sha)
	sc, state, challenge, _ := f.pressApproveMerge(47, sha)
	f.gh.issue("code-wh", challenge, humanID)
	act.mu.Lock()
	act.refuse = true
	act.mu.Unlock()
	it, err := f.store.ItemByNumber(context.Background(), f.repoID("demos"), memory.KindPR, 47)
	if err != nil {
		t.Fatal(err)
	}
	act.before = func() {
		if _, err := f.store.Commit(context.Background(), f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-merge", To: "merging",
			InputKind: "webhook", Actor: "cwinters8"}); err != nil {
			t.Error(err)
		}
	}
	if loc := f.callback(state, "code-wh", sc, f.cookie).Header().Get("Location"); loc != "/" {
		t.Fatalf("callback location %q", loc)
	}
	if len(f.edits()) != 1 {
		t.Fatalf("edits %v", f.edits())
	}
}

func TestApproveMergeGitHubRefusesApprovesNothing(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	sha := strings.Repeat("ab", 20)
	f.heldReviewed(sha)
	f.gh.mu.Lock()
	f.gh.editStatus = http.StatusUnprocessableEntity
	f.gh.mu.Unlock()
	sc, state, challenge, _ := f.pressApproveMerge(47, sha)
	f.gh.issue("code-no", challenge, humanID)
	if loc := f.callback(state, "code-no", sc, f.cookie).Header().Get("Location"); loc != "/?answer=merge-failed" {
		t.Fatalf("callback location %q", loc)
	}
	if len(act.calls()) != 0 {
		t.Fatal("the merge was approved though GitHub refused the review")
	}
	if !strings.Contains(f.get("/?answer=merge-failed").Body.String(), "GitHub did not take your approval") {
		t.Error("no notice after GitHub refused the review")
	}
	// Someone else's sign-in reviews nothing.
	f.gh.mu.Lock()
	f.gh.editStatus = 0
	f.gh.mu.Unlock()
	sc, state, challenge, _ = f.pressApproveMerge(47, sha)
	f.gh.issue("code-other", challenge, humanID+1)
	f.callback(state, "code-other", sc, f.cookie)
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("a merge was approved with someone else's sign-in")
	}
}

func TestApproveMergeRefusals(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	sha := strings.Repeat("ab", 20)
	f.heldReviewed(sha)
	for _, tc := range []struct {
		name string
		n    int
		sha  string
	}{
		{"another head", 47, strings.Repeat("cd", 20)},
		{"a PR in review", 6, sha},
		{"an issue", 7, sha},
	} {
		_, _, _, loc := f.pressApproveMerge(tc.n, tc.sha)
		if loc != "/?refused=1" {
			t.Errorf("%s: %q", tc.name, loc)
		}
	}
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Error("a refused press reached GitHub or the table")
	}
}
