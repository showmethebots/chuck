package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/setupapp"
)

// Cookie names. The __Host- prefix makes a browser refuse either cookie
// unless it is Secure, has Path=/ and no Domain, so no other host can set
// or shadow them.
const (
	sessionCookie = "__Host-chuck_session"
	stateCookie   = "__Host-chuck_oauth"
)

const (
	// SessionTTL is how long a session lives without use. Every
	// authenticated request slides it forward.
	SessionTTL = 7 * 24 * time.Hour
	// stateTTL bounds a login between /login and /oauth/callback.
	stateTTL = 10 * time.Minute
	// callbackLimit is how many /oauth/callback requests with a good
	// state are served a minute to one client IP, and callbackCeiling to
	// all clients together.
	callbackLimit   = 10
	callbackCeiling = 60
	// csrfField is the hidden form field every mutating route checks.
	csrfField = "csrf"
)

// Sessions is the part of the store auth needs.
type Sessions interface {
	CreateSession(ctx context.Context, token string, sess memory.Session, at time.Time, ttl time.Duration) (memory.Session, error)
	TouchSession(ctx context.Context, token string, at time.Time, ttl time.Duration) (memory.Session, error)
	RevokeSession(ctx context.Context, token string, at time.Time) error
}

// Auth is the dashboard's GitHub login: /login, /oauth/callback and
// /logout, the session check every page sits behind, and the CSRF check
// every action sits behind.
type Auth struct {
	ClientID     string
	ClientSecret string
	// IsHuman reports whether a GitHub numeric user id may log in. It is
	// asked again on every request, so removing someone from humans ends
	// their sessions at the next restart.
	IsHuman  func(id int64) bool
	Sessions Sessions
	Log      *slog.Logger

	// GitHubURL and APIURL default to https://github.com and
	// https://api.github.com; tests point them at a fake.
	GitHubURL string
	APIURL    string
	// HTTP defaults to a client with a 10 s timeout.
	HTTP *http.Client
	// Now defaults to time.Now.
	Now func() time.Time
	// Setup is the chuck-setup App, for applies made from the dashboard
	// (setupstepup.go). Nil when it is not configured.
	Setup *setupapp.App

	mu          sync.Mutex
	windowStart time.Time
	windowCount int
	windowByIP  map[string]int
	// pending holds Approve presses waiting for their sign-in, by state
	// (stepup.go). stepUp finishes one; Pages.Mount sets it.
	pending map[string]pendingApproval
	stepUp  stepUpFinisher
	// pendingSetups holds setup presses waiting for theirs, by state.
	pendingSetups map[string]pendingSetup
	// applies counts the setup applies running. drainSetups sets draining,
	// ends stopping and waits for them.
	applies  sync.WaitGroup
	draining bool
	stopping context.Context
	stop     context.CancelFunc
}

type ctxKey struct{}

// SessionFrom returns the session Require put on the request's context.
func SessionFrom(ctx context.Context) (memory.Session, bool) {
	s, ok := ctx.Value(ctxKey{}).(memory.Session)
	return s, ok
}

func (a *Auth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Auth) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (a *Auth) githubURL() string {
	if a.GitHubURL != "" {
		return strings.TrimSuffix(a.GitHubURL, "/")
	}
	return githubOrigin
}

func (a *Auth) apiURL() string {
	if a.APIURL != "" {
		return strings.TrimSuffix(a.APIURL, "/")
	}
	return "https://api.github.com"
}

// Mount adds the unauthenticated login routes and /logout to mux.
func (a *Auth) Mount(mux *http.ServeMux) {
	mux.Handle("GET /signin", Page(http.HandlerFunc(signin)))
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /oauth/callback", a.callback)
	mux.Handle("POST /logout", a.Action(http.HandlerFunc(a.logout)))
}

// signinPage is where a signed-out page request lands (#177): chuck's own
// page, with the home screen icon and manifest tags, and a link to /login.
// It is fixed text with no data, so anyone may read it. It exists because
// iOS reads a page's title and icon without the session cookie: sent
// straight on to GitHub, it read GitHub's page and icon instead of chuck's.
const signinPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="dark light">
<title>chuck</title>
<link rel="stylesheet" href="/static/chuck.css">
<link rel="manifest" href="/static/manifest.json">
<link rel="icon" type="image/png" href="/static/favicon.png">
<link rel="apple-touch-icon" href="/static/apple-touch-icon.png">
<meta name="apple-mobile-web-app-title" content="chuck">
<meta name="theme-color" content="#fbf8f1" media="(prefers-color-scheme: light)">
<meta name="theme-color" content="#0d0d12" media="(prefers-color-scheme: dark)">
</head>
<body>
<header class="bar"><a class="brand" href="/">chuck</a></header>
<main class="signin">
<img src="/static/icon-192.png" alt="" width="120" height="120">
<h1>chuck</h1>
<p>Sign in with GitHub to see what needs you.</p>
<p><a class="signin-go" href="/login">Sign in with GitHub</a></p>
</main>
</body>
</html>
`

// signin serves signinPage.
func signin(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, signinPage)
}

// randomToken returns 32 random bytes, base64url without padding.
func randomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on Linux
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// login starts the GitHub web flow: no scopes, a random state and a PKCE
// verifier held in a 10-minute cookie scoped to this browser.
func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	state, verifier := randomToken(), randomToken()
	http.SetCookie(w, &http.Cookie{
		Name: stateCookie, Value: state + "." + verifier, Path: "/",
		MaxAge: int(stateTTL / time.Second), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	q := url.Values{
		"client_id":             {a.ClientID},
		"state":                 {state},
		"code_challenge":        {pkceChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"allow_signup":          {"false"},
	}
	http.Redirect(w, r, a.githubURL()+"/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

// allowCallback is a fixed one-minute window, per client (see rateKey) and over all
// clients: the callback is the only route that spends GitHub calls per
// request without a session. Only callbacks whose state matched their
// cookie are counted, so bare requests cannot use up the window, and one
// client using up its own share leaves the rest theirs.
func (a *Auth) allowCallback(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if now.Sub(a.windowStart) >= time.Minute || now.Before(a.windowStart) || a.windowByIP == nil {
		a.windowStart, a.windowCount, a.windowByIP = now, 0, map[string]int{}
	}
	if a.windowCount >= callbackCeiling || a.windowByIP[ip] >= callbackLimit {
		return false
	}
	a.windowCount++
	a.windowByIP[ip]++
	return true
}

// clientIP is Fly's view of the caller, falling back to the socket peer.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("Fly-Client-IP"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// rateKey is the client a callback is counted against: an IPv4 address,
// or the /64 an IPv6 address is in, since one host is usually handed a
// whole /64. Anything that does not parse is counted as itself.
func rateKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
}

func (a *Auth) failLogin(w http.ResponseWriter, r *http.Request, status int, why string, attrs ...any) {
	a.Log.Warn("dashboard login failed", append([]any{"ip", clientIP(r), "reason", why}, attrs...)...)
	http.Error(w, http.StatusText(status), status)
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// callback finishes the web flow. The state cookie is cleared whatever
// happens, so a state is good for one attempt. An id not in humans gets
// a 403 and nothing is stored.
func (a *Auth) callback(w http.ResponseWriter, r *http.Request) {
	if isStepUp(r) {
		a.finishApproval(w, r)
		return
	}
	if isSetupStepUp(r) {
		a.finishSetup(w, r)
		return
	}
	c, err := r.Cookie(stateCookie)
	clearCookie(w, stateCookie)
	if err != nil {
		a.failLogin(w, r, http.StatusBadRequest, "no state cookie")
		return
	}
	state, verifier, ok := strings.Cut(c.Value, ".")
	got := r.URL.Query().Get("state")
	if !ok || state == "" || verifier == "" || subtle.ConstantTimeCompare([]byte(state), []byte(got)) != 1 {
		a.failLogin(w, r, http.StatusBadRequest, "state mismatch")
		return
	}
	if !a.allowCallback(rateKey(clientIP(r))) {
		a.failLogin(w, r, http.StatusTooManyRequests, "rate limited")
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		a.failLogin(w, r, http.StatusForbidden, "github refused", "error", truncate(e, 100))
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		a.failLogin(w, r, http.StatusBadRequest, "no code")
		return
	}
	token, err := a.exchange(r.Context(), code, verifier)
	if err != nil {
		a.failLogin(w, r, http.StatusForbidden, "code exchange failed", "err", err.Error())
		return
	}
	id, login, err := a.user(r.Context(), token)
	if err != nil {
		a.failLogin(w, r, http.StatusBadGateway, "reading the user failed", "err", err.Error())
		return
	}
	if a.IsHuman == nil || !a.IsHuman(id) {
		a.failLogin(w, r, http.StatusForbidden, "not in humans", "user_id", id, "login", login)
		return
	}
	sessToken := randomToken()
	if _, err := a.Sessions.CreateSession(r.Context(), sessToken,
		memory.Session{UserID: id, Login: login, CSRF: randomToken()}, a.now(), SessionTTL); err != nil {
		a.Log.Error("storing a dashboard session failed", "err", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	a.setSession(w, sessToken)
	a.Log.Info("dashboard login", "ip", clientIP(r), "user_id", id, "login", login)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *Auth) setSession(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/",
		MaxAge: int(SessionTTL / time.Second), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// exchange trades the code for a user token, sending the PKCE verifier.
// GitHub refuses a code used before or a verifier that does not match
// the challenge /login sent.
func (a *Auth) exchange(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{
		"client_id":     {a.ClientID},
		"client_secret": {a.ClientSecret},
		"code":          {code},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.githubURL()+"/login/oauth/access_token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.client().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return "", fmt.Errorf("token response: status %d: %w", resp.StatusCode, err)
	}
	if body.Error != "" {
		return "", fmt.Errorf("token response: %s", truncate(body.Error, 100))
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return "", fmt.Errorf("token response: status %d, no token", resp.StatusCode)
	}
	return body.AccessToken, nil
}

// user reads the numeric id and login behind a user token.
func (a *Auth) user(ctx context.Context, token string) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.apiURL()+"/user", nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := a.client().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("GET /user: status %d", resp.StatusCode)
	}
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&u); err != nil {
		return 0, "", fmt.Errorf("GET /user: %w", err)
	}
	if u.ID <= 0 {
		return 0, "", errors.New("GET /user: no id")
	}
	return u.ID, u.Login, nil
}

// Require serves next only with a live session, sliding its expiry and
// putting it on the request's context. Without one, a GET or HEAD is sent
// to /signin and anything else gets a 401.
func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		var sess memory.Session
		if err == nil && c.Value != "" {
			sess, err = a.Sessions.TouchSession(r.Context(), c.Value, a.now(), SessionTTL)
			if err == nil && (a.IsHuman == nil || !a.IsHuman(sess.UserID)) {
				// Removed from humans since logging in: end the session.
				a.Log.Warn("dashboard session revoked: user no longer in humans",
					"ip", clientIP(r), "user_id", sess.UserID, "login", sess.Login)
				if rerr := a.Sessions.RevokeSession(r.Context(), c.Value, a.now()); rerr != nil {
					a.Log.Error("revoking a dashboard session failed", "err", rerr)
				}
				err = memory.ErrNotFound
			}
		} else if err == nil {
			err = memory.ErrNotFound
		}
		if err != nil {
			if !errors.Is(err, memory.ErrNotFound) && !errors.Is(err, http.ErrNoCookie) {
				a.Log.Error("reading a dashboard session failed", "err", err)
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, "/signin", http.StatusFound)
				return
			}
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		a.setSession(w, c.Value)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

// Action wraps a mutating route: it must be a POST from a live session
// whose CSRF token is in the form's csrf field. The handler reads the
// actor from SessionFrom.
func (a *Auth) Action(next http.Handler) http.Handler {
	return a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		sess, _ := SessionFrom(r.Context())
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		got := r.PostFormValue(csrfField)
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(sess.CSRF)) != 1 {
			a.Log.Warn("dashboard action refused: bad csrf token", "ip", clientIP(r), "login", sess.Login, "path", r.URL.Path)
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// logout revokes the session and clears its cookie.
func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := a.Sessions.RevokeSession(r.Context(), c.Value, a.now()); err != nil {
			a.Log.Error("revoking a dashboard session failed", "err", err)
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
	}
	sess, _ := SessionFrom(r.Context())
	a.Log.Info("dashboard logout", "login", sess.Login)
	// Drop the refreshed cookie Require set, so the clearing one is the
	// only session cookie in the response.
	w.Header().Del("Set-Cookie")
	clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
