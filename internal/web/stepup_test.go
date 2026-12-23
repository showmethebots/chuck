package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// waiting adds issue #9 to demos, waiting for approval.
func (f *pagesFixture) waiting() {
	f.t.Helper()
	if _, err := f.store.Commit(context.Background(), f.clock(),
		memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindIssue, Number: 9, Title: "Approve me"},
			To: "awaiting-approval", InputKind: "verdict", Actor: "chuck"}); err != nil {
		f.t.Fatal(err)
	}
}

// pressApprove presses Approve criteria on #9 and returns the step-up
// cookie and the state and challenge GitHub was sent.
func (f *pagesFixture) pressApprove() (*http.Cookie, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/9/act", f.form("action", "approve"))
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("approve press: status %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		f.t.Fatal(err)
	}
	q := loc.Query()
	if loc.Path != "/login/oauth/authorize" || q.Get("client_id") != "cid" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "" || q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("login") == "" {
		f.t.Fatalf("approve redirect: %s", loc)
	}
	c := cookieNamed(rec, stepUpCookie)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Value != q.Get("state") {
		f.t.Fatalf("step-up cookie: %+v", c)
	}
	return c, q.Get("state"), q.Get("code_challenge")
}

func (f *pagesFixture) labels() []string {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	return append([]string(nil), f.gh.labels...)
}

func (f *pagesFixture) revoked() []string {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	return append([]string(nil), f.gh.revoked...)
}

func TestApproveLabelsAsThePersonThenApproves(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.waiting()
	sc, state, challenge := f.pressApprove()
	if len(act.calls()) != 0 || len(f.labels()) != 0 {
		t.Fatal("the press acted before the sign-in came back")
	}
	f.gh.issue("code-s", challenge, humanID)
	rec := f.callback(state, "code-s", sc, f.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/showmethebots/demos/i/9" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Header().Get("Location"), f.log)
	}
	if got := f.labels(); !slices.Equal(got, []string{"user-code-s /repos/showmethebots/demos/issues/9/labels " + loop.LabelReady}) {
		t.Fatalf("labels %v", got)
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-s"}) {
		t.Fatalf("revoked %v", got)
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 9 || calls[0].kind != memory.KindIssue || calls[0].in.Action != loop.ActionApprove ||
		calls[0].in.ActorID != humanID || calls[0].repoID != f.repoID("demos") {
		t.Fatalf("calls %+v", calls)
	}
	if c := cookieNamed(rec, stepUpCookie); c == nil || c.MaxAge >= 0 {
		t.Fatalf("step-up cookie not cleared: %+v", c)
	}
	if strings.Contains(f.log.String(), "user-code-s") {
		t.Fatal("the token reached the log")
	}
	// The state is spent.
	if rec := f.callback(state, "code-s", sc, f.cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed state: status %d", rec.Code)
	}
	if len(f.labels()) != 1 || len(act.calls()) != 1 {
		t.Fatal("a replayed state acted again")
	}
}

func TestApproveRefusals(t *testing.T) {
	t.Run("not waiting for approval", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		rec := f.postForm("/r/showmethebots/demos/i/8/act", f.form("action", "approve"))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/showmethebots/demos/i/8?refused=1" {
			t.Fatalf("approve on a ready item: %d %q", rec.Code, rec.Header().Get("Location"))
		}
		if cookieNamed(rec, stepUpCookie) != nil || len(act.calls()) != 0 {
			t.Fatal("a refused approve started a sign-in or acted")
		}
	})
	t.Run("another session finishes it", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		sc, state, challenge := f.pressApprove()
		other := f.login("code-2")
		f.gh.issue("code-s", challenge, humanID)
		if rec := f.callback(state, "code-s", sc, other); rec.Code != http.StatusForbidden {
			t.Fatalf("another session: status %d", rec.Code)
		}
		if len(f.labels()) != 0 || len(act.calls()) != 0 {
			t.Fatal("another session's callback labeled or acted")
		}
	})
	t.Run("no session", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		sc, state, challenge := f.pressApprove()
		f.gh.issue("code-s", challenge, humanID)
		if rec := f.callback(state, "code-s", sc); rec.Code != http.StatusForbidden {
			t.Fatalf("no session: status %d", rec.Code)
		}
		if len(f.labels()) != 0 || len(act.calls()) != 0 {
			t.Fatal("a callback without the session labeled or acted")
		}
	})
	t.Run("GitHub signs in someone else", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		sc, state, challenge := f.pressApprove()
		f.gh.issue("code-s", challenge, otherID)
		rec := f.callback(state, "code-s", sc, f.cookie)
		if rec.Header().Get("Location") != "/r/showmethebots/demos/i/9?approval=failed" {
			t.Fatalf("someone else: %d %q", rec.Code, rec.Header().Get("Location"))
		}
		if len(f.labels()) != 0 || len(act.calls()) != 0 {
			t.Fatal("someone else's token labeled or acted")
		}
		if got := f.revoked(); !slices.Equal(got, []string{"user-code-s"}) {
			t.Fatalf("revoked %v", got)
		}
		if b := f.get("/r/showmethebots/demos/i/9?approval=failed").Body.String(); !strings.Contains(b, "nothing was approved") {
			t.Fatal("no notice after a failed approval")
		}
	})
	t.Run("GitHub refuses the label", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		f.gh.labelStatus = http.StatusForbidden
		sc, state, challenge := f.pressApprove()
		f.gh.issue("code-s", challenge, humanID)
		rec := f.callback(state, "code-s", sc, f.cookie)
		if rec.Header().Get("Location") != "/r/showmethebots/demos/i/9?approval=failed" || len(act.calls()) != 0 {
			t.Fatalf("refused label: %q, calls %+v", rec.Header().Get("Location"), act.calls())
		}
		if got := f.revoked(); !slices.Equal(got, []string{"user-code-s"}) {
			t.Fatalf("revoked %v", got)
		}
	})
	t.Run("the person declines", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		sc, state, _ := f.pressApprove()
		q := url.Values{"state": {state}, "error": {"access_denied"}}
		rec := f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), sc, f.cookie)
		if rec.Header().Get("Location") != "/r/showmethebots/demos/i/9?approval=failed" || len(act.calls()) != 0 || len(f.labels()) != 0 {
			t.Fatalf("declined: %q", rec.Header().Get("Location"))
		}
	})
	t.Run("a state without its cookie is a login", func(t *testing.T) {
		f, act := newActionsFixture(t)
		f.seed()
		f.waiting()
		_, state, challenge := f.pressApprove()
		f.gh.issue("code-s", challenge, humanID)
		if rec := f.callback(state, "code-s", f.cookie); rec.Code != http.StatusBadRequest {
			t.Fatalf("no step-up cookie: status %d", rec.Code)
		}
		if len(f.labels()) != 0 || len(act.calls()) != 0 {
			t.Fatal("a callback without the step-up cookie labeled or acted")
		}
	})
}

func TestWithdrawApprovalIsAPress(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	rec := f.postForm("/r/showmethebots/demos/i/8/act", f.form("action", "unapprove"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/showmethebots/demos/i/8" {
		t.Fatalf("withdraw: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if calls := act.calls(); len(calls) != 1 || calls[0].in.Action != loop.ActionUnapprove || calls[0].in.ActorID != humanID {
		t.Fatalf("calls %+v", calls)
	}
	if len(f.labels()) != 0 {
		t.Fatal("withdrawing labeled something")
	}
}

// Browsers apply form-action to every redirect a form's POST follows, so
// the page's CSP must let Approve criteria's redirect reach GitHub, and
// nothing else beyond chuck.
func TestPageCSPLetsApproveReachGitHub(t *testing.T) {
	var formAction []string
	for _, d := range strings.Split(PageCSP, ";") {
		if f := strings.Fields(d); len(f) > 0 && f[0] == "form-action" {
			formAction = f[1:]
		}
	}
	if !slices.Equal(formAction, []string{"'self'", "https://github.com"}) {
		t.Fatalf("form-action %v; want 'self' and GitHub only", formAction)
	}
	if (&Auth{}).githubURL() != "https://github.com" {
		t.Fatal("the sign-in origin and the CSP disagree")
	}
}
