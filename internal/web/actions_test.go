package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// fakeActor records presses. It takes every press unless refuse is set,
// as the transition table would refuse one that does not fit the state.
type fakeActor struct {
	reason string // the loop's reason for a refused press
	mu     sync.Mutex
	refuse bool
	got    []actCall
	// before, if set, runs at the start of each Act, as another delivery
	// landing first would.
	before func()
}

type actCall struct {
	repoID int64
	kind   string
	number int
	in     loop.DashboardInput
}

func (a *fakeActor) Act(_ context.Context, repoID int64, kind string, number int, in loop.DashboardInput) (loop.Result, error) {
	if a.before != nil {
		a.before()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, actCall{repoID, kind, number, in})
	if a.refuse {
		reason := a.reason
		if reason == "" {
			reason = "refused"
		}
		return loop.Result{Reason: reason}, nil
	}
	return loop.Result{Changes: []loop.Change{{To: loop.StateClosed}}}, nil
}

func (a *fakeActor) calls() []actCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]actCall(nil), a.got...)
}

func newActionsFixture(t *testing.T) (*pagesFixture, *fakeActor) {
	t.Helper()
	f := newAuthFixture(t)
	act := &fakeActor{}
	p := &Pages{Store: f.store, Log: f.auth.Log, Actions: act, Now: f.clock}
	f.h = (&Server{Log: f.auth.Log, Auth: f.auth, Pages: p}).Handler()
	return &pagesFixture{authFixture: f, cookie: f.login("code-1"), pages: p}, act
}

func (f *pagesFixture) postForm(path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.do(req, f.cookie)
}

func (f *pagesFixture) form(kv ...string) url.Values {
	v := url.Values{csrfField: {f.csrf(f.cookie)}}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func (f *pagesFixture) repoID(name string) int64 {
	f.t.Helper()
	r, err := f.store.RepoByName(context.Background(), "showmethebots", name)
	if err != nil {
		f.t.Fatal(err)
	}
	return r.ID
}

func TestItemPageDrawsTheButtonsItsStateTakes(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	csrf := f.csrf(f.cookie)
	body := f.get("/r/showmethebots/demos/i/7").Body.String()
	for _, want := range []string{
		`action="/r/showmethebots/demos/i/7/act"`, `value="close_out"`, `name="csrf" value="` + csrf + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("needs-human item page lacks %s", want)
		}
	}
	// A ready item offers only Withdraw approval; the review PR's run has ended.
	if b := f.get("/r/showmethebots/demos/i/8").Body.String(); !strings.Contains(b, `value="unapprove"`) || strings.Count(b, `class="act"`) != 1 {
		t.Errorf("ready item page: want one form, Withdraw approval")
	}
	if b := f.get("/r/showmethebots/demos/i/6").Body.String(); strings.Contains(b, `class="act"`) {
		t.Errorf("/r/showmethebots/demos/i/6 draws an action form")
	}
	if b := f.get("/r/showmethebots/demos").Body.String(); !strings.Contains(b, `action="/r/showmethebots/demos/intake"`) {
		t.Error("repo page lacks Start intake")
	}
	// The read-only repo offers nothing.
	if b := f.get("/r/showmethebots/other").Body.String(); strings.Contains(b, "/intake") {
		t.Error("read-only repo offers Start intake")
	}
}

func TestButtonsFollowTheState(t *testing.T) {
	rp := memory.Repo{Enabled: true}
	names := func(bs []button) string {
		var s []string
		for _, b := range bs {
			s = append(s, string(b.Action))
		}
		return strings.Join(s, ",")
	}
	open := &memory.Run{ID: 3}
	for _, tc := range []struct {
		name string
		it   memory.Item
		open *memory.Run
		sha  string
		want string
	}{
		{"approve", memory.Item{Kind: memory.KindIssue, State: "awaiting-approval"}, nil, "", "approve"},
		{"approve merge", memory.Item{Kind: memory.KindPR, State: "awaiting-merge"}, nil, "abc123", "approve_merge"},
		{"no reviewed head, no merge", memory.Item{Kind: memory.KindPR, State: "awaiting-merge"}, nil, "", ""},
		{"promote", memory.Item{Kind: memory.KindPR, State: "awaiting-prod-approval"}, nil, "", "promote"},
		{"re-queue and close out", memory.Item{Kind: memory.KindPR, State: "needs-human", EscalatedFrom: "review"}, nil, "", "requeue,close_out"},
		{"no re-queue while a run is open", memory.Item{Kind: memory.KindPR, State: "needs-human", EscalatedFrom: "review"}, open, "", "close_out"},
		{"no re-queue to a removed state", memory.Item{Kind: memory.KindPR, State: "needs-human", EscalatedFrom: "sweep"}, nil, "", "close_out"},
		{"run next stage", memory.Item{Kind: memory.KindPR, State: "review", PendingStage: "review"}, nil, "", "run_stage"},
		{"no run for a removed stage", memory.Item{Kind: memory.KindPR, State: "review", PendingStage: "sweep"}, nil, "", ""},
		{"withdraw a ready approval", memory.Item{Kind: memory.KindIssue, State: "ready"}, nil, "", "unapprove"},
		{"withdraw an unstaffed approval", memory.Item{Kind: memory.KindIssue, State: "unstaffed"}, nil, "", "unapprove"},
		{"take it back once building", memory.Item{Kind: memory.KindIssue, State: "building", Builder: "tinker"}, nil, "", "release"},
		{"nothing once it has a PR", memory.Item{Kind: memory.KindIssue, State: "in-pr", Builder: "tinker"}, nil, "", ""},
	} {
		if got := names(itemButtons(rp, tc.it, tc.open, tc.sha)); got != tc.want {
			t.Errorf("%s: buttons %q, want %q", tc.name, got, tc.want)
		}
	}
	if bs := itemButtons(memory.Repo{}, memory.Item{State: "needs-human"}, nil, ""); bs != nil {
		t.Errorf("read-only repo: %v", bs)
	}
	requeue := itemButtons(rp, memory.Item{Kind: memory.KindPR, State: "needs-human", EscalatedFrom: "merging"}, nil, "")
	if requeue[0].Label != "Re-queue to awaiting-merge" {
		t.Errorf("re-queue button: %+v", requeue[0])
	}
	bs := itemButtons(rp, memory.Item{Kind: memory.KindPR, State: "awaiting-merge"}, nil, "abc123")
	if bs[0].SHA != "abc123" || !strings.Contains(bs[0].Confirm, "your approval goes on the PR as you") {
		t.Errorf("approve merge button: %+v", bs[0])
	}
}

func TestReviewedSHAIsTheNewestReviewVerdict(t *testing.T) {
	v := func(sha string) string {
		return `{"outcome":"posted","summary":"s","reviewed_sha":"` + sha + `","comment_url":"https://github.com/o/r/pull/1#issuecomment-1","comment_sha256":"` + strings.Repeat("a", 64) + `","findings_count":0,"skills_not_run":[]}`
	}
	runs := []memory.Run{
		{ID: 1, Stage: "review", VerdictJSON: v(strings.Repeat("1", 40))},
		{ID: 3, Stage: "sweep", VerdictJSON: `{}`},
		{ID: 2, Stage: "review", VerdictJSON: v(strings.Repeat("2", 40))},
		{ID: 4, Stage: "review"},
	}
	got := reviewedSHAOf(runs)
	if got != strings.Repeat("2", 40) {
		t.Fatalf("reviewed sha %q", got)
	}
	if reviewedSHAOf(nil) != "" || reviewedSHAOf([]memory.Run{{ID: 1, Stage: "review", VerdictJSON: "not json"}}) != "" {
		t.Fatal("a missing or bad verdict names a sha")
	}
}

func TestAPressActsAsTheSessionUser(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/showmethebots/demos/i/7" {
		t.Fatalf("press: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	calls := act.calls()
	if len(calls) != 1 {
		t.Fatalf("calls %+v", calls)
	}
	c := calls[0]
	if c.repoID != f.repoID("demos") || c.kind != memory.KindIssue || c.number != 7 ||
		c.in.Action != loop.ActionCloseOut || c.in.ActorID != humanID || c.in.Actor == "" {
		t.Fatalf("call %+v", c)
	}

	f.postForm("/r/showmethebots/demos/i/6/act", f.form("action", "run_stage", "stage", "sweep"))
	calls = act.calls()
	if c := calls[1]; c.kind != memory.KindPR || c.in.Stage != "sweep" {
		t.Fatalf("run stage %+v", c)
	}
}

func TestARefusedPressReloadsWithANotice(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	act.refuse = true
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "approve"))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !refusedTo(loc, "/r/showmethebots/demos/i/7") {
		t.Fatalf("refused press: %d %q", rec.Code, loc)
	}
	if b := f.get(loc).Body.String(); !strings.Contains(b, `class="notice"`) {
		t.Fatal("no notice on the reloaded page")
	}
	if b := f.get("/r/showmethebots/demos/i/7").Body.String(); strings.Contains(b, `class="notice"`) {
		t.Fatal("notice without a refused press")
	}
}

func TestBadPressesNeverReachTheTable(t *testing.T) {
	f, act := newActionsFixture(t)
	s := f.seed()
	for _, tc := range []struct {
		name, path string
		form       url.Values
		want       int
	}{
		{"no csrf", "/r/showmethebots/demos/i/7/act", url.Values{"action": {"close_out"}}, http.StatusForbidden},
		{"another session's csrf", "/r/showmethebots/demos/i/7/act",
			url.Values{"action": {"close_out"}, csrfField: {f.csrf(f.login("code-2"))}}, http.StatusForbidden},
		{"unknown action", "/r/showmethebots/demos/i/7/act", f.form("action", "merge_now"), http.StatusBadRequest},
		{"start intake on an item route", "/r/showmethebots/demos/i/7/act", f.form("action", "start_intake"), http.StatusBadRequest},
		{"run stage without a stage", "/r/showmethebots/demos/i/6/act", f.form("action", "run_stage"), http.StatusBadRequest},
		{"approve merge without a sha", "/r/showmethebots/demos/i/6/act", f.form("action", "approve_merge"), http.StatusBadRequest},
		{"cancel without a run", "/r/showmethebots/demos/i/6/act", f.form("action", "cancel_run"), http.StatusBadRequest},
		{"item not in the loop", "/r/showmethebots/demos/i/99/act", f.form("action", "close_out"), http.StatusNotFound},
		{"unknown repo", "/r/showmethebots/nope/i/7/act", f.form("action", "close_out"), http.StatusNotFound},
		{"intake without a number", "/r/showmethebots/demos/intake", f.form("number", "x"), http.StatusBadRequest},
		{"cancel another repo's run", "/r/showmethebots/demos/runs/" + itoa(s.otherRun) + "/cancel", f.form(), http.StatusNotFound},
	} {
		if rec := f.postForm(tc.path, tc.form); rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/r/showmethebots/demos/i/7/act?action=close_out&"+csrfField+"="+url.QueryEscape(f.csrf(f.cookie)), nil)
	if rec := f.do(req, f.cookie); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET on an action: status %d", rec.Code)
	}
	// Without a session a press is a 401, not a redirect.
	f.cookie = &http.Cookie{Name: sessionCookie, Value: "forged"}
	if rec := f.postForm("/r/showmethebots/demos/i/7/act", url.Values{"action": {"close_out"}, csrfField: {"x"}}); rec.Code != http.StatusUnauthorized {
		t.Errorf("forged session: status %d", rec.Code)
	}
	if calls := act.calls(); len(calls) != 0 {
		t.Fatalf("bad presses reached the table: %+v", calls)
	}
}

func TestStartIntakeAndCancel(t *testing.T) {
	f, act := newActionsFixture(t)
	s := f.seed()
	if rec := f.postForm("/r/showmethebots/demos/intake", f.form("number", " #12 ")); rec.Code != http.StatusSeeOther ||
		rec.Header().Get("Location") != "/r/showmethebots/demos/i/12" {
		t.Fatalf("start intake: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// PR 6 is in the loop: intake on its number is refused before the table.
	if rec := f.postForm("/r/showmethebots/demos/intake", f.form("number", "6")); !refusedTo(rec.Header().Get("Location"), "/r/showmethebots/demos/i/6") {
		t.Fatalf("intake on a PR number: %q", rec.Header().Get("Location"))
	}
	// An open run in the enabled repo, on the review PR.
	ctx := context.Background()
	pr, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindPR, 6)
	if err != nil {
		t.Fatal(err)
	}
	at := f.clock()
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: pr.ID, Stage: "review", Image: "img", Model: "claude-x", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "review", Ref: "abc", TokenHash: memory.HashToken("t3"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	runPath := "/r/showmethebots/demos/runs/" + itoa(run.ID)
	for _, path := range []string{runPath, "/repos", "/r/showmethebots/demos/i/6"} {
		if b := f.get(path).Body.String(); !strings.Contains(b, `action="`+runPath+`/cancel"`) {
			t.Errorf("%s has no Cancel for the open run", path)
		}
	}
	if b := f.get("/r/showmethebots/demos/runs/" + itoa(s.run)).Body.String(); strings.Contains(b, "/cancel") {
		t.Error("an ended run offers Cancel")
	}
	if rec := f.postForm(runPath+"/cancel", f.form()); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != runPath {
		t.Fatalf("cancel: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := f.postForm(runPath+"/cancel", f.form("back", "home")); rec.Header().Get("Location") != "/" {
		t.Fatalf("cancel from home went to %q", rec.Header().Get("Location"))
	}
	if rec := f.postForm(runPath+"/cancel", f.form("back", "https://evil.example")); rec.Header().Get("Location") != runPath {
		t.Fatalf("back is not an allowlist: %q", rec.Header().Get("Location"))
	}
	calls := act.calls()
	if c := calls[0]; c.kind != memory.KindIssue || c.number != 12 || c.in.Action != loop.ActionStartIntake || c.in.Number != 12 {
		t.Fatalf("start intake call %+v", c)
	}
	if c := calls[1]; c.kind != memory.KindPR || c.number != 6 || c.in.Action != loop.ActionCancelRun || c.in.RunID != run.ID {
		t.Fatalf("cancel call %+v", c)
	}
	// The read-only repo's run is refused without asking the table.
	n := len(calls)
	otherPath := "/r/showmethebots/other/runs/" + itoa(s.otherRun)
	if rec := f.postForm(otherPath+"/cancel", f.form()); !refusedTo(rec.Header().Get("Location"), otherPath) {
		t.Fatalf("read-only cancel: %q", rec.Header().Get("Location"))
	}
	if len(act.calls()) != n {
		t.Fatal("a read-only repo's press reached the table")
	}
}

func TestReadOnlyPagesHaveNoActions(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	for _, path := range []string{"/", "/r/showmethebots/demos", "/r/showmethebots/demos/i/7", "/r/showmethebots/other/runs/1"} {
		if b := f.get(path).Body.String(); strings.Contains(b, `class="act"`) {
			t.Errorf("%s draws an action without Actions", path)
		}
	}
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out"))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("action route without Actions: status %d", rec.Code)
	}
}

func TestActionPagesCarryTheCSP(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out"))
	if rec.Header().Get("Content-Security-Policy") != PageCSP || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("action headers: %v", rec.Header())
	}
}

func TestRepoPageRowsCarryTheirButtons(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	at := f.clock()
	repo := f.repoID("demos")
	// Two items escalated from review, one with a run still open: only the
	// other may be re-queued.
	c, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 20, Title: "Escalated"}, EscalatedFrom: "review", To: "needs-human", InputKind: "tick", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindPR, Number: 21, Title: "Escalated, running"}, EscalatedFrom: "review", To: "needs-human", InputKind: "tick", Actor: "chuck"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[1].ItemID, Stage: "review", Image: "img", Model: "claude-x", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "review", Ref: "abc", TokenHash: memory.HashToken("t21"), DeadlineAt: at.Add(time.Hour)}, at); err != nil {
		t.Fatal(err)
	}
	body := f.get("/r/showmethebots/demos").Body.String()
	form := func(n int) string { return `action="/r/showmethebots/demos/i/` + itoa(int64(n)) + `/act"` }
	for _, want := range []string{form(7), form(20), form(21), `name="back" value="repo"`, `value="requeue"`} {
		if !strings.Contains(body, want) {
			t.Errorf("repo page lacks %s", want)
		}
	}
	if strings.Count(body, `value="requeue"`) != 1 {
		t.Error("re-queue drawn for an item with an open run")
	}
	// A ready item is queued work, not an ask: Withdraw approval is on its
	// own page only.
	if strings.Contains(body, form(8)) || strings.Contains(body, `value="unapprove"`) {
		t.Error("ready item #8 has Withdraw approval on the repo page")
	}
	if rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out", "back", "repo")); rec.Code != http.StatusSeeOther ||
		rec.Header().Get("Location") != "/r/showmethebots/demos" {
		t.Fatalf("press from the repo page: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// back is an allowlist, not a URL.
	if rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out", "back", "https://evil.example")); rec.Header().Get("Location") != "/r/showmethebots/demos/i/7" {
		t.Fatalf("back is not an allowlist: %q", rec.Header().Get("Location"))
	}
	act.refuse = true
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "close_out", "back", "repo"))
	loc := rec.Header().Get("Location")
	if !refusedTo(loc, "/r/showmethebots/demos") {
		t.Fatalf("refused press from the repo page: %q", loc)
	}
	if b := f.get(loc).Body.String(); !strings.Contains(b, `class="notice"`) {
		t.Fatal("no notice on the reloaded repo page")
	}
	if strings.Contains(body, `class="notice"`) {
		t.Fatal("notice on the repo page without a refused press")
	}
	// The read-only repo's rows carry nothing.
	if b := f.get("/r/showmethebots/other").Body.String(); strings.Contains(b, `class="act"`) {
		t.Error("read-only repo page draws an action")
	}
}
