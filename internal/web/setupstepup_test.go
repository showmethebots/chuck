package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/setupapp"
)

// setupFixture is the auth fixture with the setup App configured and one
// route that presses, as a setup page's form does.
type setupFixture struct {
	*authFixture
	session *http.Cookie
	// apply is the next press's work; nil records the call.
	apply SetupApply
	ran   int
	done  []error
	// actor is who the done page saw on its request.
	actor string
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	f := &setupFixture{authFixture: newAuthFixture(t)}
	f.auth.Setup = &setupapp.App{
		ClientID: "setup-cid", ClientSecret: "setup-secret",
		GitHubURL: f.auth.GitHubURL, APIURL: f.auth.APIURL,
	}
	mux := http.NewServeMux()
	mux.Handle("/", f.h)
	mux.Handle("POST /apply", f.auth.Action(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apply := f.apply
		if apply == nil {
			apply = func(ctx context.Context, c *setupapp.Client) error {
				f.ran++
				return c.Do(ctx, http.MethodPost, "/repos/showmethebots/demos/issues/1/labels",
					map[string][]string{"labels": {"x"}}, nil)
			}
		}
		f.auth.BeginSetup(w, r, apply, func(w http.ResponseWriter, r *http.Request, err error) {
			sess, _ := SessionFrom(r.Context())
			f.actor = sess.Login
			f.done = append(f.done, err)
			_, _ = w.Write([]byte("done"))
		})
	})))
	f.h = mux
	f.session = f.login("code-login")
	return f
}

func (f *setupFixture) press() *httptest.ResponseRecorder {
	f.t.Helper()
	return f.post("/apply", f.csrf(f.session), f.session)
}

// pressed presses and returns the step-up cookie and the state, with code
// issued for it to user.
func (f *setupFixture) pressed(code string, user int64) (*http.Cookie, string) {
	f.t.Helper()
	rec := f.press()
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("press: status %d %s", rec.Code, rec.Body)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		f.t.Fatal(err)
	}
	q := loc.Query()
	if loc.Path != "/login/oauth/authorize" || q.Get("client_id") != "setup-cid" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "" || q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("login") == "" {
		f.t.Fatalf("press redirect: %s", loc)
	}
	c := cookieNamed(rec, setupCookie)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Value != q.Get("state") {
		f.t.Fatalf("setup cookie: %+v", c)
	}
	f.gh.mu.Lock()
	f.gh.codes[code] = fakeCode{challenge: q.Get("code_challenge"), userID: user, client: "setup-cid"}
	f.gh.mu.Unlock()
	return c, q.Get("state")
}

func (f *setupFixture) github() (labels, revoked []string) {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	return slices.Clone(f.gh.labels), slices.Clone(f.gh.revoked)
}

func TestSetupAppliesAsThePersonAndRevokes(t *testing.T) {
	f := newSetupFixture(t)
	sc, state := f.pressed("code-s", humanID)
	if f.ran != 0 || len(f.done) != 0 {
		t.Fatal("the press applied before the sign-in came back")
	}
	rec := f.callback(state, "code-s", sc, f.session)
	if rec.Code != http.StatusOK || rec.Body.String() != "done" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Body, f.log)
	}
	if rec.Header().Get("Content-Security-Policy") != PageCSP {
		t.Errorf("CSP %q", rec.Header().Get("Content-Security-Policy"))
	}
	if c := cookieNamed(rec, setupCookie); c == nil || c.MaxAge >= 0 {
		t.Errorf("setup cookie not cleared: %+v", c)
	}
	if f.ran != 1 || len(f.done) != 1 || f.done[0] != nil || f.actor == "" {
		t.Fatalf("ran %d, done %v, actor %q", f.ran, f.done, f.actor)
	}
	labels, revoked := f.github()
	if len(labels) != 1 || !strings.HasPrefix(labels[0], "user-code-s ") {
		t.Errorf("written as %q, want the person's token", labels)
	}
	// The login's token is not revoked by chuck; only the apply's is.
	if !slices.Equal(revoked, []string{"user-code-s"}) {
		t.Errorf("revoked %q", revoked)
	}
	if strings.Contains(f.log.String(), "user-code-s") {
		t.Error("the token is in the log")
	}

	// The same callback again applies nothing: a press is good once.
	rec = f.callback(state, "code-s", sc, f.session)
	if rec.Code != http.StatusBadRequest || f.ran != 1 {
		t.Errorf("replay: %d, ran %d", rec.Code, f.ran)
	}
}

func TestSetupRefused(t *testing.T) {
	cases := []struct {
		name string
		// finish answers a press whose code was issued to user.
		user   int64
		finish func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder
		status int
		// done is the error the done page gets; nil means no done page.
		done    error
		revoked bool
	}{
		{name: "signed in as someone else", user: humanID + 1, status: http.StatusOK,
			done: setupapp.ErrWrongPerson, revoked: true,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				return f.callback(state, "code-s", sc, f.session)
			}},
		{name: "another session", user: humanID, status: http.StatusForbidden,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				return f.callback(state, "code-s", sc, f.login("code-other"))
			}},
		{name: "no session", user: humanID, status: http.StatusForbidden,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				return f.callback(state, "code-s", sc)
			}},
		{name: "no longer a human", user: humanID, status: http.StatusForbidden,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				f.mu.Lock()
				f.removed = true
				f.mu.Unlock()
				return f.callback(state, "code-s", sc, f.session)
			}},
		{name: "expired", user: humanID, status: http.StatusBadRequest,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				f.advance(stateTTL)
				return f.callback(state, "code-s", sc, f.session)
			}},
		{name: "another browser", user: humanID, status: http.StatusBadRequest,
			finish: func(f *setupFixture, _ *http.Cookie, state string) *httptest.ResponseRecorder {
				return f.callback(state, "code-s", f.session)
			}},
		{name: "refused on GitHub", user: humanID, status: http.StatusOK, done: errSetupSignIn,
			finish: func(f *setupFixture, sc *http.Cookie, state string) *httptest.ResponseRecorder {
				q := url.Values{"state": {state}, "error": {"access_denied"}}
				return f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), sc, f.session)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupFixture(t)
			sc, state := f.pressed("code-s", tc.user)
			rec := tc.finish(f, sc, state)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d\n%s", rec.Code, tc.status, f.log)
			}
			if tc.done == nil && len(f.done) != 0 || tc.done != nil && (len(f.done) != 1 || !errors.Is(f.done[0], tc.done)) {
				t.Errorf("done %v, want %v", f.done, tc.done)
			}
			labels, revoked := f.github()
			if f.ran != 0 || len(labels) != 0 {
				t.Errorf("applied: ran %d, wrote %q", f.ran, labels)
			}
			if got := len(revoked) == 1; got != tc.revoked {
				t.Errorf("revoked %q", revoked)
			}
		})
	}
}

func TestSetupNeedsCSRF(t *testing.T) {
	f := newSetupFixture(t)
	rec := f.post("/apply", "wrong", f.session)
	if rec.Code != http.StatusForbidden || cookieNamed(rec, setupCookie) != nil || len(f.auth.pendingSetups) != 0 {
		t.Fatalf("status %d, %d pending", rec.Code, len(f.auth.pendingSetups))
	}
}

func TestSetupNotConfigured(t *testing.T) {
	for name, app := range map[string]*setupapp.App{
		"no App":    nil,
		"no secret": {ClientID: "setup-cid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			f.auth.Setup = app
			rec := f.press()
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Location") != "" || len(f.auth.pendingSetups) != 0 {
				t.Fatalf("status %d, location %q, %d pending", rec.Code, rec.Header().Get("Location"), len(f.auth.pendingSetups))
			}
		})
	}
}

func TestSetupPendingIsBounded(t *testing.T) {
	f := newSetupFixture(t)
	for range maxPending {
		f.pressed("code-s", humanID)
	}
	if rec := f.press(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
	f.advance(stateTTL)
	f.pressed("code-s", humanID)
}

// A closed tab does not stop an apply. chuck stopping does, and Run does not
// return until the token is revoked.
func TestSetupApplyOutlivesTheRequestNotChuck(t *testing.T) {
	f := newSetupFixture(t)
	f.gh.holdRevoke = make(chan struct{})
	var release sync.Once
	releaseRevoke := func() { release.Do(func() { close(f.gh.holdRevoke) }) }
	defer releaseRevoke()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	chuck, stop := context.WithCancel(context.Background())
	defer stop()
	stopped := make(chan error, 1)
	srv := &Server{Log: f.auth.Log, Auth: f.auth, Interval: time.Hour}
	go func() { stopped <- srv.Run(chuck, ln) }()

	reqCtx, closeTab := context.WithCancel(context.Background())
	defer closeTab()
	f.apply = func(ctx context.Context, _ *setupapp.Client) error {
		closeTab()
		if err := ctx.Err(); err != nil {
			t.Errorf("a closed tab ended the apply: %v", err)
		}
		stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("still running after chuck began to stop")
		}
	}
	sc, state := f.pressed("code-s", humanID)
	later, laterState := f.pressed("code-later", humanID)
	q := url.Values{"state": {state}, "code": {"code-s"}}
	req := httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil).WithContext(reqCtx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		f.do(req, sc, f.session)
	}()

	select {
	case <-stopped:
		t.Fatal("Run returned with the token not yet revoked")
	case <-time.After(500 * time.Millisecond):
	}
	releaseRevoke()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return once the token was revoked")
	}
	<-finished
	if len(f.done) != 1 || !errors.Is(f.done[0], context.Canceled) {
		t.Fatalf("done %v\n%s", f.done, f.log)
	}

	// A sign-in that comes back now is not traded for a token.
	f.callback(laterState, "code-later", later, f.session)
	if len(f.done) != 2 || !errors.Is(f.done[1], errSetupStopping) {
		t.Fatalf("done %v", f.done)
	}
	if _, revoked := f.github(); !slices.Equal(revoked, []string{"user-code-s"}) {
		t.Errorf("revoked %q", revoked)
	}
}
