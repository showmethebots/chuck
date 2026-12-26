package web

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
)

const (
	humanID = 1234567
	otherID = 7654321
)

// fakeGitHub is GitHub's web flow: each code is good once, only with the
// verifier whose challenge it was issued for.
type fakeGitHub struct {
	mu        sync.Mutex
	codes     map[string]fakeCode
	exchanges int
	// labels records each label added with a user token, as
	// "token path label"; labelStatus, if set, refuses them instead.
	labels      []string
	labelStatus int
	// revoked records each token revoked with the client's credentials.
	revoked []string
	// bodies are issue bodies by path, read and edited with a user token
	// (a review's is "commit_id event body"); edits records each edit or
	// review as "token path"; editStatus, if set, refuses them instead.
	bodies     map[string]string
	edits      []string
	editStatus int
	// heads are PRs' head shas by path, as GitHub answers a PR read with a
	// user token; a PR not listed is not found.
	heads map[string]string
	// holdRevoke, if set, makes a revoke wait until it is closed.
	holdRevoke chan struct{}
}

type fakeCode struct {
	challenge string
	userID    int64
	used      bool
	// client is the App the code was issued to; empty is chuck's ("cid").
	client string
}

func (f *fakeGitHub) issue(code, challenge string, userID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codes[code] = fakeCode{challenge: challenge, userID: userID}
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete && f.holdRevoke != nil {
		<-f.holdRevoke
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/login/oauth/access_token":
		f.exchanges++
		_ = r.ParseForm()
		id := r.PostForm.Get("client_id")
		if secret := map[string]string{"cid": "csecret", "setup-cid": "setup-secret"}[id]; secret == "" || r.PostForm.Get("client_secret") != secret {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "incorrect_client_credentials"})
			return
		}
		c, ok := f.codes[r.PostForm.Get("code")]
		if !ok || c.used || cmp.Or(c.client, "cid") != id {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
			return
		}
		c.used = true
		f.codes[r.PostForm.Get("code")] = c
		if pkceChallenge(r.PostForm.Get("code_verifier")) != c.challenge {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "user-" + r.PostForm.Get("code")})
	case "/user":
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer user-")
		c, ok := f.codes[tok]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": c.userID, "login": "u" + tok})
	case "/applications/cid/token", "/applications/setup-cid/token":
		want := "cid csecret"
		if strings.Contains(r.URL.Path, "setup-cid") {
			want = "setup-cid setup-secret"
		}
		if u, p, ok := r.BasicAuth(); r.Method != http.MethodDelete || !ok || u+" "+p != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.revoked = append(f.revoked, body.AccessToken)
		w.WriteHeader(http.StatusNoContent)
	default:
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/labels") {
			if f.labelStatus != 0 {
				w.WriteHeader(f.labelStatus)
				return
			}
			var body struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			f.labels = append(f.labels, tok+" "+r.URL.Path+" "+strings.Join(body.Labels, ","))
			_, _ = w.Write([]byte("[]"))
			return
		}
		if sha, ok := f.heads[r.URL.Path]; ok && r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "open", "head": map[string]string{"sha": sha}})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/reviews") {
			if f.editStatus != 0 {
				w.WriteHeader(f.editStatus)
				return
			}
			var body struct {
				CommitID string `json:"commit_id"`
				Event    string `json:"event"`
				Body     string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if f.bodies == nil {
				f.bodies = map[string]string{}
			}
			f.bodies[r.URL.Path] = body.CommitID + " " + body.Event + " " + body.Body
			f.edits = append(f.edits, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" "+r.URL.Path)
			_, _ = w.Write([]byte("{}"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/repos/") && strings.Contains(r.URL.Path, "/issues/") && !strings.HasSuffix(r.URL.Path, "/labels") {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]string{"body": f.bodies[r.URL.Path]})
				return
			case http.MethodPost:
				if !strings.HasSuffix(r.URL.Path, "/comments") {
					break
				}
				if f.editStatus != 0 {
					w.WriteHeader(f.editStatus)
					return
				}
				var body struct {
					Body string `json:"body"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if f.bodies == nil {
					f.bodies = map[string]string{}
				}
				f.bodies[r.URL.Path] = body.Body
				f.edits = append(f.edits, tok+" "+r.URL.Path)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte("{}"))
				return
			case http.MethodPatch:
				if f.editStatus != 0 {
					w.WriteHeader(f.editStatus)
					return
				}
				var body struct {
					Body string `json:"body"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if f.bodies == nil {
					f.bodies = map[string]string{}
				}
				f.bodies[r.URL.Path] = body.Body
				f.edits = append(f.edits, tok+" "+r.URL.Path)
				_, _ = w.Write([]byte("{}"))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

type authFixture struct {
	t     *testing.T
	gh    *fakeGitHub
	store *memory.Store
	sess  *countingSessions
	auth  *Auth
	h     http.Handler
	log   *syncBuffer
	now   time.Time
	mu    sync.Mutex
	// removed takes humanID out of humans.
	removed bool
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	ctx := context.Background()
	store, err := memory.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	gh := &fakeGitHub{codes: map[string]fakeCode{}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	f := &authFixture{t: t, gh: gh, store: store, sess: &countingSessions{Store: store}, log: &syncBuffer{},
		now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	f.auth = &Auth{
		ClientID: "cid", ClientSecret: "csecret",
		IsHuman: func(id int64) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return id == humanID && !f.removed
		},
		Sessions:  f.sess,
		Log:       slog.New(slog.NewTextHandler(f.log, nil)),
		GitHubURL: srv.URL, APIURL: srv.URL, HTTP: srv.Client(),
		Now: f.clock,
	}
	s := &Server{Log: f.auth.Log, Auth: f.auth}
	mux := http.NewServeMux()
	mux.Handle("/", s.Handler())
	mux.Handle("GET /page", f.auth.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, _ := SessionFrom(r.Context())
		_, _ = w.Write([]byte("hello " + sess.Login))
	})))
	// No method in the pattern, so Action itself must refuse a GET.
	mux.Handle("/act", f.auth.Action(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, _ := SessionFrom(r.Context())
		_, _ = w.Write([]byte("actor " + sess.Login))
	})))
	f.h = mux
	return f
}

func (f *authFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *authFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func (f *authFixture) do(req *http.Request, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.RemoteAddr = "203.0.113.9:4444"
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// startLogin runs /login and returns the state cookie, the state and the
// PKCE challenge GitHub was sent.
func (f *authFixture) startLogin() (*http.Cookie, string, string) {
	f.t.Helper()
	rec := f.do(httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusFound {
		f.t.Fatalf("/login: status %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		f.t.Fatal(err)
	}
	q := loc.Query()
	if loc.Path != "/login/oauth/authorize" || q.Get("client_id") != "cid" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "" || q.Get("state") == "" || q.Get("code_challenge") == "" {
		f.t.Fatalf("/login redirect: %s", loc)
	}
	c := cookieNamed(rec, stateCookie)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 || c.Path != "/" {
		f.t.Fatalf("state cookie: %+v", c)
	}
	return c, q.Get("state"), q.Get("code_challenge")
}

func (f *authFixture) callback(state, code string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	q := url.Values{"state": {state}, "code": {code}}
	return f.do(httptest.NewRequest(http.MethodGet, "/oauth/callback?"+q.Encode(), nil), cookies...)
}

// login logs userID in and returns the session cookie.
func (f *authFixture) login(code string) *http.Cookie {
	f.t.Helper()
	sc, state, challenge := f.startLogin()
	f.gh.issue(code, challenge, humanID)
	rec := f.callback(state, code, sc)
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("callback: status %d: %s\n%s", rec.Code, rec.Body, f.log)
	}
	c := cookieNamed(rec, sessionCookie)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode ||
		c.MaxAge != int(SessionTTL/time.Second) || c.Path != "/" {
		f.t.Fatalf("session cookie: %+v", c)
	}
	return c
}

func (f *authFixture) sessionRows() int {
	f.sess.mu.Lock()
	defer f.sess.mu.Unlock()
	return f.sess.created
}

// countingSessions counts the sessions auth creates.
type countingSessions struct {
	*memory.Store
	mu      sync.Mutex
	created int
}

func (c *countingSessions) CreateSession(ctx context.Context, token string, sess memory.Session, at time.Time, ttl time.Duration) (memory.Session, error) {
	c.mu.Lock()
	c.created++
	c.mu.Unlock()
	return c.Store.CreateSession(ctx, token, sess, at, ttl)
}

func (f *authFixture) csrf(c *http.Cookie) string {
	f.t.Helper()
	sess, err := f.store.TouchSession(context.Background(), c.Value, f.clock(), SessionTTL)
	if err != nil {
		f.t.Fatal(err)
	}
	return sess.CSRF
}

func (f *authFixture) post(path, csrf string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	form := url.Values{}
	if csrf != "" {
		form.Set(csrfField, csrf)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return f.do(req, cookies...)
}

func TestLoginCreatesASession(t *testing.T) {
	f := newAuthFixture(t)
	c := f.login("good")
	rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello ugood" {
		t.Fatalf("page: %d %q", rec.Code, rec.Body)
	}
	if !strings.Contains(f.log.String(), "dashboard login") {
		t.Fatalf("login not logged:\n%s", f.log)
	}
}

func TestCallbackRefusals(t *testing.T) {
	cases := []struct {
		name   string
		run    func(f *authFixture) *httptest.ResponseRecorder
		status int
		reason string
	}{
		{"no state cookie", func(f *authFixture) *httptest.ResponseRecorder {
			_, state, challenge := f.startLogin()
			f.gh.issue("c1", challenge, humanID)
			return f.callback(state, "c1")
		}, http.StatusBadRequest, "no state cookie"},
		{"bad state", func(f *authFixture) *httptest.ResponseRecorder {
			sc, _, challenge := f.startLogin()
			f.gh.issue("c1", challenge, humanID)
			return f.callback("forged", "c1", sc)
		}, http.StatusBadRequest, "state mismatch"},
		{"state from another login", func(f *authFixture) *httptest.ResponseRecorder {
			sc, _, _ := f.startLogin()
			_, state2, challenge2 := f.startLogin()
			f.gh.issue("c1", challenge2, humanID)
			return f.callback(state2, "c1", sc)
		}, http.StatusBadRequest, "state mismatch"},
		{"replayed code", func(f *authFixture) *httptest.ResponseRecorder {
			f.login("c1")
			f.sess.mu.Lock()
			f.sess.created = 0
			f.sess.mu.Unlock()
			sc, state, _ := f.startLogin()
			return f.callback(state, "c1", sc)
		}, http.StatusForbidden, "code exchange failed"},
		{"pkce mismatch", func(f *authFixture) *httptest.ResponseRecorder {
			sc, state, _ := f.startLogin()
			f.gh.issue("c1", pkceChallenge("someone else's verifier"), humanID)
			return f.callback(state, "c1", sc)
		}, http.StatusForbidden, "code exchange failed"},
		{"user not in humans", func(f *authFixture) *httptest.ResponseRecorder {
			sc, state, challenge := f.startLogin()
			f.gh.issue("c1", challenge, otherID)
			return f.callback(state, "c1", sc)
		}, http.StatusForbidden, "not in humans"},
		{"github error", func(f *authFixture) *httptest.ResponseRecorder {
			sc, state, _ := f.startLogin()
			return f.do(httptest.NewRequest(http.MethodGet,
				"/oauth/callback?state="+url.QueryEscape(state)+"&error=access_denied", nil), sc)
		}, http.StatusForbidden, "github refused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthFixture(t)
			rec := tc.run(f)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if c := cookieNamed(rec, sessionCookie); c != nil {
				t.Fatalf("session cookie set: %+v", c)
			}
			if n := f.sessionRows(); n != 0 {
				t.Fatalf("%d session rows stored", n)
			}
			if c := cookieNamed(rec, stateCookie); c == nil || c.MaxAge >= 0 {
				t.Fatalf("state cookie not cleared: %+v", c)
			}
			log := f.log.String()
			if !strings.Contains(log, "dashboard login failed") || !strings.Contains(log, "ip=203.0.113.9") ||
				!strings.Contains(log, tc.reason) {
				t.Fatalf("failed login not logged with ip and %q:\n%s", tc.reason, log)
			}
		})
	}
}

func TestCallbackIsRateLimited(t *testing.T) {
	f := newAuthFixture(t)
	// A callback with a good state from ip, refused for its unknown code
	// once it is past the limiter.
	try := func(ip string) int {
		sc, state, _ := f.startLogin()
		req := httptest.NewRequest(http.MethodGet, "/oauth/callback?state="+url.QueryEscape(state)+"&code=unknown", nil)
		req.Header.Set("Fly-Client-IP", ip)
		return f.do(req, sc).Code
	}
	// Requests without a good state are never counted.
	for range 3 * callbackCeiling {
		if rec := f.callback("x", "y"); rec.Code != http.StatusBadRequest {
			t.Fatalf("bare callback: status %d", rec.Code)
		}
	}
	for i := range callbackLimit {
		if code := try("198.51.100.1"); code != http.StatusForbidden {
			t.Fatalf("callback %d: status %d", i, code)
		}
	}
	if code := try("198.51.100.1"); code != http.StatusTooManyRequests {
		t.Fatalf("callback past the per-IP limit: status %d", code)
	}
	// Another client still gets in, up to the overall ceiling.
	n := callbackLimit
	for ip := 2; n < callbackCeiling; ip++ {
		for range callbackLimit {
			if code := try(fmt.Sprintf("198.51.100.%d", ip)); code != http.StatusForbidden {
				t.Fatalf("callback %d from another IP: status %d", n, code)
			}
			n++
		}
	}
	if code := try("192.0.2.1"); code != http.StatusTooManyRequests {
		t.Fatalf("callback past the ceiling: status %d", code)
	}
	if f.gh.exchanges != callbackCeiling {
		t.Fatalf("%d code exchanges, want %d", f.gh.exchanges, callbackCeiling)
	}
	f.advance(time.Minute)
	if code := try("198.51.100.1"); code != http.StatusForbidden {
		t.Fatalf("callback in the next minute: status %d", code)
	}
}

func TestRemovedHumanLosesTheSession(t *testing.T) {
	f := newAuthFixture(t)
	c := f.login("good")
	f.mu.Lock()
	f.removed = true
	f.mu.Unlock()
	if rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c); rec.Code != http.StatusFound {
		t.Fatalf("page after removal: status %d", rec.Code)
	}
	// Revoked, not just refused: putting them back does not revive it.
	f.mu.Lock()
	f.removed = false
	f.mu.Unlock()
	if rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c); rec.Code != http.StatusFound {
		t.Fatalf("page after re-adding: status %d", rec.Code)
	}
	if !strings.Contains(f.log.String(), "no longer in humans") {
		t.Fatalf("revocation not logged:\n%s", f.log)
	}
}

func TestSessions(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		f := newAuthFixture(t)
		rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/signin" {
			t.Fatalf("status %d to %q", rec.Code, rec.Header().Get("Location"))
		}
	})
	t.Run("forged", func(t *testing.T) {
		f := newAuthFixture(t)
		f.login("good")
		rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil),
			&http.Cookie{Name: sessionCookie, Value: randomToken()})
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/signin" {
			t.Fatalf("status %d to %q", rec.Code, rec.Header().Get("Location"))
		}
		if rec := f.post("/act", "x", &http.Cookie{Name: sessionCookie, Value: randomToken()}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forged POST: status %d", rec.Code)
		}
	})
	t.Run("expired", func(t *testing.T) {
		f := newAuthFixture(t)
		c := f.login("good")
		f.advance(SessionTTL + time.Second)
		if rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c); rec.Code != http.StatusFound {
			t.Fatalf("status %d", rec.Code)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		f := newAuthFixture(t)
		c := f.login("good")
		rec := f.post("/logout", f.csrf(c), c)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("logout: status %d", rec.Code)
		}
		if cl := cookieNamed(rec, sessionCookie); cl == nil || cl.MaxAge >= 0 {
			t.Fatalf("logout did not clear the cookie: %+v", cl)
		}
		if rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c); rec.Code != http.StatusFound {
			t.Fatalf("page after logout: status %d", rec.Code)
		}
	})
	t.Run("sliding", func(t *testing.T) {
		f := newAuthFixture(t)
		c := f.login("good")
		for range 3 {
			f.advance(SessionTTL - time.Hour)
			rec := f.do(httptest.NewRequest(http.MethodGet, "/page", nil), c)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			if cl := cookieNamed(rec, sessionCookie); cl == nil || cl.MaxAge != int(SessionTTL/time.Second) {
				t.Fatalf("cookie not refreshed: %+v", cl)
			}
		}
	})
}

func TestActionsNeedCSRF(t *testing.T) {
	f := newAuthFixture(t)
	c := f.login("good")
	other := f.login("second")
	if rec := f.post("/act", "", c); rec.Code != http.StatusForbidden {
		t.Fatalf("missing token: status %d", rec.Code)
	}
	if rec := f.post("/act", f.csrf(other), c); rec.Code != http.StatusForbidden {
		t.Fatalf("other session's token: status %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/act?"+csrfField+"="+url.QueryEscape(f.csrf(c)), nil)
	if rec := f.do(req, c); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on an action: status %d", rec.Code)
	}
	if rec := f.do(httptest.NewRequest(http.MethodGet, "/logout", nil), c); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /logout: status %d", rec.Code)
	}
	if rec := f.post("/logout", "", c); rec.Code != http.StatusForbidden {
		t.Fatalf("logout without token: status %d", rec.Code)
	}
	rec := f.post("/act", f.csrf(c), c)
	if rec.Code != http.StatusOK || rec.Body.String() != "actor ugood" {
		t.Fatalf("good token: %d %q", rec.Code, rec.Body)
	}
}

func TestEveryResponseIsNosniff(t *testing.T) {
	f := newAuthFixture(t)
	for _, path := range []string{"/healthz", "/signin", "/login", "/oauth/callback", "/nowhere"} {
		rec := f.do(httptest.NewRequest(http.MethodGet, path, nil))
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options %q", path, got)
		}
	}
}

func TestRateKey(t *testing.T) {
	for in, want := range map[string]string{
		"198.51.100.7":              "198.51.100.7",
		"::ffff:198.51.100.7":       "198.51.100.7",
		"2001:db8:1:2:aaaa::1":      "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb:cccc::9": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":           "2001:db8:1:3::/64",
		"fe80::1%eth0":              "fe80::/64",
		"not an ip":                 "not an ip",
	} {
		if got := rateKey(in); got != want {
			t.Errorf("rateKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOneIPv6SubnetSharesALimit(t *testing.T) {
	f := newAuthFixture(t)
	for i := range callbackLimit + 1 {
		sc, state, _ := f.startLogin()
		req := httptest.NewRequest(http.MethodGet, "/oauth/callback?state="+url.QueryEscape(state)+"&code=unknown", nil)
		req.Header.Set("Fly-Client-IP", fmt.Sprintf("2001:db8:1:2::%x", i+1))
		code := f.do(req, sc).Code
		want := http.StatusForbidden
		if i == callbackLimit {
			want = http.StatusTooManyRequests
		}
		if code != want {
			t.Fatalf("callback %d from the same /64: status %d, want %d", i, code, want)
		}
	}
}
