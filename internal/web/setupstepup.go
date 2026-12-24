package web

// Applying a repo or org setup from the dashboard (#114).
//
// A setup write is made as the person who pressed, through the chuck-setup
// App, so it takes a step-up like an approval (stepup.go): the press keeps
// the work in memory under a random state and sends the browser to GitHub's
// authorize page for chuck-setup. The callback takes the state only with the
// cookie set on that browser and only from the session that pressed, and
// setupapp runs the work only if GitHub names that same person, then revokes
// the token. The token never reaches this package.

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/setupapp"
)

const (
	// setupCookie holds the state of one pending apply. It is apart from
	// stepUpCookie, so an approval and an apply do not cancel each other.
	setupCookie = "__Host-chuck_setup"
	// setupTimeout bounds one apply.
	setupTimeout = 5 * time.Minute
)

var (
	// errSetupSignIn is a sign-in for an apply that GitHub did not finish.
	errSetupSignIn = errors.New("GitHub did not sign you in, so nothing was applied")
	// errSetupStopping is a sign-in that came back while chuck was stopping.
	errSetupStopping = errors.New("chuck is restarting, so nothing was applied; try again")
)

// SetupApply is the work of one press, run as the person who pressed. It
// holds what the page showed them, so what runs is what they approved.
type SetupApply func(context.Context, *setupapp.Client) error

// SetupDone writes the response once the apply has ended and its token is
// revoked. The request's context holds the session, and the response
// carries PageCSP. An error that wraps setupapp.ErrNotRevoked must be shown:
// the person has a token to revoke by hand.
type SetupDone func(w http.ResponseWriter, r *http.Request, err error)

// pendingSetup is a press waiting for its sign-in. Nothing in it comes from
// the request that finishes it.
type pendingSetup struct {
	sessionHash string // sha256 of the session cookie that pressed
	userID      int64
	verifier    string
	apply       SetupApply
	done        SetupDone
	expires     time.Time
}

// BeginSetup starts the step-up sign-in for an apply. Its route must sit
// behind Action, which checks the session and the CSRF token. With no setup
// App configured it answers 503 and keeps nothing.
func (a *Auth) BeginSetup(w http.ResponseWriter, r *http.Request, apply SetupApply, done SetupDone) {
	sess, _ := SessionFrom(r.Context())
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" || sess.UserID <= 0 {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	state, verifier := randomToken(), randomToken()
	var to string
	if a.Setup != nil {
		to, err = a.Setup.AuthorizeURL(state, pkceChallenge(verifier), sess.Login)
	}
	if a.Setup == nil || err != nil {
		http.Error(w, "the setup App is not configured", http.StatusServiceUnavailable)
		return
	}
	a.mu.Lock()
	now := a.now()
	for k, v := range a.pendingSetups {
		if !now.Before(v.expires) {
			delete(a.pendingSetups, k)
		}
	}
	if len(a.pendingSetups) >= maxPending {
		a.mu.Unlock()
		a.Log.Warn("setup refused: too many waiting on GitHub", "login", sess.Login)
		http.Error(w, "too many applies waiting; try again in a few minutes", http.StatusServiceUnavailable)
		return
	}
	if a.pendingSetups == nil {
		a.pendingSetups = map[string]pendingSetup{}
	}
	a.pendingSetups[state] = pendingSetup{
		sessionHash: memory.HashToken(c.Value), userID: sess.UserID, verifier: verifier,
		apply: apply, done: done, expires: now.Add(stateTTL),
	}
	a.mu.Unlock()

	setStateCookie(w, setupCookie, state)
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// isSetupStepUp reports whether a callback is for a pending apply.
func isSetupStepUp(r *http.Request) bool {
	c, err := r.Cookie(setupCookie)
	got := r.URL.Query().Get("state")
	return err == nil && c.Value != "" && got != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(got)) == 1
}

// finishSetup is the callback for a pending apply. The pending entry and the
// cookie are spent whatever happens, so a press applies at most once.
func (a *Auth) finishSetup(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	clearCookie(w, setupCookie)
	a.mu.Lock()
	p, ok := a.pendingSetups[state]
	delete(a.pendingSetups, state)
	a.mu.Unlock()
	if !ok || !a.now().Before(p.expires) {
		a.failLogin(w, r, http.StatusBadRequest, "setup: no pending apply for this state")
		return
	}
	if !a.allowCallback(rateKey(clientIP(r))) {
		a.failLogin(w, r, http.StatusTooManyRequests, "setup: rate limited")
		return
	}
	sess, ok := a.pressingSession(w, r, "setup", p.sessionHash, p.userID)
	if !ok {
		return
	}
	finish := func(err error) {
		r := r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess))
		Page(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.done(w, r, err) })).ServeHTTP(w, r)
		// Run may be waiting only on this handler: send the page now.
		_ = http.NewResponseController(w).Flush()
	}
	if e := r.URL.Query().Get("error"); e != "" {
		a.Log.Warn("setup: github refused the sign-in", "login", sess.Login, "error", truncate(e, 100))
		finish(errSetupSignIn)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		finish(errSetupSignIn)
		return
	}
	// Held until the outcome is logged and shown, not only until the revoke.
	stopping, release, ok := a.holdSetup()
	if !ok {
		a.Log.Warn("setup: refused while stopping", "login", sess.Login)
		finish(errSetupStopping)
		return
	}
	defer release()
	err := a.applySetup(r.Context(), stopping, code, p)
	switch {
	case errors.Is(err, setupapp.ErrNotRevoked):
		a.Log.Error("setup: the sign-in token was not revoked", "login", sess.Login, "err", err.Error())
	case err != nil:
		a.Log.Warn("setup: apply failed", "login", sess.Login, "err", err.Error())
	default:
		a.Log.Info("setup: applied", "login", sess.Login)
	}
	finish(err)
}

// holdSetup makes drainSetups wait until release is called. It returns the
// context that ends when chuck is stopping, or false if it already is.
func (a *Auth) holdSetup() (stopping context.Context, release func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.draining {
		return nil, nil, false
	}
	stopping = a.stoppingLocked()
	a.applies.Add(1)
	return stopping, a.applies.Done, true
}

// applySetup runs the apply apart from the request: a closed tab must not
// stop it half way. It ends at setupTimeout, or early when stopping does, so
// that the token is revoked before the process exits.
func (a *Auth) applySetup(ctx, stopping context.Context, code string, p pendingSetup) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupTimeout)
	defer cancel()
	stop := context.AfterFunc(stopping, cancel)
	defer stop()
	return a.Setup.ApplyWeb(ctx, code, p.verifier, p.userID, p.apply)
}

// stoppingLocked is the context drainSetups ends. a.mu must be held.
func (a *Auth) stoppingLocked() context.Context {
	if a.stopping == nil {
		a.stopping, a.stop = context.WithCancel(context.Background())
	}
	return a.stopping
}

// drainSetups is one of Server.Run's background jobs, which Run waits for.
// When ctx ends it refuses new applies, ends the ones running and returns
// once each has revoked its token and answered.
func (a *Auth) drainSetups(ctx context.Context) {
	<-ctx.Done()
	a.mu.Lock()
	a.draining = true
	a.stoppingLocked()
	a.stop()
	a.mu.Unlock()
	a.applies.Wait()
}
