package web

// Approving as the person who pressed (#104).
//
// Approve criteria adds loop:ready to the issue as the person who pressed
// it, with a user token from a fresh sign-in to chuck's App, so the
// label's actor on GitHub is that person and not chuck's App. A minion
// builder (minions #157) counts chuck's builder label only on an issue a
// person labeled loop:ready, because chuck's workers act on GitHub as
// chuck's App too, so a label chuck's App adds proves nothing.
//
// The press keeps a pending approval in memory under a random state and
// sends the browser to GitHub's authorize page, which comes straight back
// for someone who already signed in to the dashboard. The callback takes
// the state only with the cookie set on that browser, the session only if
// it is the one that pressed, and the token only if GitHub says it is the
// same person. It adds the label, revokes the token and only then applies
// the approval as the session's user. The token is never stored or
// logged, and lives only in that one request.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

const (
	// stepUpCookie holds the state of one pending approval, so only the
	// browser that pressed can finish it.
	stepUpCookie = "__Host-chuck_stepup"
	// maxPending bounds the approvals waiting on GitHub at once.
	maxPending = 64
	// revokeTimeout bounds the revoke, which runs even if the request was
	// cancelled.
	revokeTimeout = 15 * time.Second
)

// errNotApproved is a press whose sign-in or label GitHub did not take.
var errNotApproved = errors.New("GitHub did not add loop:ready as the person")

// errMovedOn is an answer whose issue no longer takes one by the time its
// sign-in came back, so nothing was written.
var errMovedOn = errors.New("the item moved on during the sign-in")

// pendingApproval is an Approve press waiting for its sign-in. Every
// field comes from the session or chuck's store, never from the request
// that finishes it.
type pendingApproval struct {
	sessionHash string // sha256 of the session cookie that pressed
	userID      int64
	login       string
	repo        memory.Repo
	numbers     []int
	closeAfter  int // an approach to close once every number is approved
	// answer, when set, makes this an answer, not an approval (#134): it
	// is appended to the one issue in numbers as the person, and no label
	// is added. requeue says the issue waits in needs-human on intake's
	// questions, so Re-queue, not Reintake, sends it back to intake.
	answer  string
	requeue bool
	// sendBack makes the answer feedback on a held PR (#154): it is
	// posted on the one PR in numbers as the person's own comment, and
	// the PR then goes back to its builder.
	sendBack bool
	// mergeSHA makes this Approve merge (#161): an approving review of
	// exactly this commit, the reviewed head the card showed, goes on the
	// one PR in numbers as the person, so a code owner's review GitHub
	// requires is theirs, and only then is the merge approved in chuck.
	mergeSHA string
	// still, for an answer, checks again after the sign-in and before
	// any edit that the issue still takes one; errMovedOn if not.
	still    func(context.Context) error
	back     string
	verifier string
	expires  time.Time
}

// stepUpFinisher is what the callback hands a signed-in approval to: the
// pages, which hold the store and the table.
type stepUpFinisher func(w http.ResponseWriter, r *http.Request, sess memory.Session, p pendingApproval, labeled []int, err error)

// beginApproval starts the sign-in for an Approve press. The session must
// be on the request's context (the route sits behind Action).
func (a *Auth) beginApproval(w http.ResponseWriter, r *http.Request, rp memory.Repo, numbers []int, closeAfter int, back string) {
	a.beginStepUp(w, r, pendingApproval{repo: rp, numbers: append([]int(nil), numbers...), closeAfter: closeAfter, back: back})
}

// beginAnswer starts the sign-in for an answer to chuck on issue n
// (#134): the answer goes onto the issue as the person, like a label.
func (a *Auth) beginAnswer(w http.ResponseWriter, r *http.Request, rp memory.Repo, n int, answer string, requeue bool,
	still func(context.Context) error, back string) {
	a.beginStepUp(w, r, pendingApproval{repo: rp, numbers: []int{n}, answer: answer, requeue: requeue, still: still, back: back})
}

// beginSendBack starts the sign-in for feedback on held PR n (#154): the
// feedback goes onto the PR as the person's own comment.
func (a *Auth) beginSendBack(w http.ResponseWriter, r *http.Request, rp memory.Repo, n int, feedback string,
	still func(context.Context) error, back string) {
	a.beginStepUp(w, r, pendingApproval{repo: rp, numbers: []int{n}, answer: feedback, sendBack: true, still: still, back: back})
}

// beginApproveMerge starts the sign-in for Approve merge on held PR n
// (#161): the person's GitHub approval of sha goes onto the PR first.
func (a *Auth) beginApproveMerge(w http.ResponseWriter, r *http.Request, rp memory.Repo, n int, sha string,
	still func(context.Context) error, back string) {
	a.beginStepUp(w, r, pendingApproval{repo: rp, numbers: []int{n}, mergeSHA: sha, still: still, back: back})
}

// beginStepUp keeps p, bound to the session that pressed, and sends the
// browser to GitHub's authorize page.
func (a *Auth) beginStepUp(w http.ResponseWriter, r *http.Request, p pendingApproval) {
	sess, _ := SessionFrom(r.Context())
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	state, verifier := randomToken(), randomToken()
	p.sessionHash, p.userID, p.login = memory.HashToken(c.Value), sess.UserID, sess.Login
	p.verifier, p.expires = verifier, a.now().Add(stateTTL)
	a.mu.Lock()
	now := a.now()
	for k, v := range a.pending {
		if !now.Before(v.expires) {
			delete(a.pending, k)
		}
	}
	if len(a.pending) >= maxPending {
		a.mu.Unlock()
		a.Log.Warn("approval refused: too many waiting on GitHub", "login", sess.Login)
		http.Error(w, "too many approvals waiting; try again in a few minutes", http.StatusServiceUnavailable)
		return
	}
	if a.pending == nil {
		a.pending = map[string]pendingApproval{}
	}
	a.pending[state] = p
	a.mu.Unlock()

	setStateCookie(w, stepUpCookie, state)
	q := url.Values{
		"client_id":             {a.ClientID},
		"state":                 {state},
		"code_challenge":        {pkceChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"allow_signup":          {"false"},
		"login":                 {sess.Login},
	}
	http.Redirect(w, r, a.githubURL()+"/login/oauth/authorize?"+q.Encode(), http.StatusSeeOther)
}

// isStepUp reports whether a callback is for a pending approval: this
// browser holds the step-up cookie and its state is the one GitHub sent
// back.
func isStepUp(r *http.Request) bool {
	c, err := r.Cookie(stepUpCookie)
	got := r.URL.Query().Get("state")
	return err == nil && c.Value != "" && got != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(got)) == 1
}

// finishApproval is the callback for a pending approval. The pending
// entry and the cookie are spent whatever happens, so a state is good for
// one attempt.
func (a *Auth) finishApproval(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	clearCookie(w, stepUpCookie)
	a.mu.Lock()
	p, ok := a.pending[state]
	delete(a.pending, state)
	a.mu.Unlock()
	if !ok || !a.now().Before(p.expires) {
		a.failLogin(w, r, http.StatusBadRequest, "approval: no pending approval for this state")
		return
	}
	if !a.allowCallback(rateKey(clientIP(r))) {
		a.failLogin(w, r, http.StatusTooManyRequests, "approval: rate limited")
		return
	}
	sess, ok := a.pressingSession(w, r, "approval", p.sessionHash, p.userID)
	if !ok {
		return
	}
	finish := a.stepUp
	if finish == nil {
		a.failLogin(w, r, http.StatusNotFound, "approval: no pages to finish it")
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		a.Log.Warn("approval: github refused the sign-in", "login", sess.Login, "error", truncate(e, 100))
		finish(w, r, sess, p, nil, errNotApproved)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		finish(w, r, sess, p, nil, errNotApproved)
		return
	}
	token, err := a.exchange(r.Context(), code, p.verifier)
	if err != nil {
		a.Log.Warn("approval: code exchange failed", "login", sess.Login, "err", err.Error())
		finish(w, r, sess, p, nil, errNotApproved)
		return
	}
	var labeled []int
	switch {
	case p.mergeSHA != "":
		labeled, err = a.reviewAs(r.Context(), token, p)
	case p.sendBack:
		labeled, err = a.feedbackAs(r.Context(), token, p)
	case p.answer != "":
		labeled, err = a.answerAs(r.Context(), token, p)
	default:
		labeled, err = a.labelAs(r.Context(), token, p)
	}
	a.revoke(r.Context(), token)
	finish(w, r, sess, p, labeled, err)
}

// setStateCookie keeps the state of one pending step-up in this browser.
func setStateCookie(w http.ResponseWriter, name, state string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: state, Path: "/",
		MaxAge: int(stateTTL / time.Second), Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// pressingSession is the session that pressed, if this request holds it and
// it is still live and still a human's. Otherwise it has answered the
// request. what names the step-up in the log.
func (a *Auth) pressingSession(w http.ResponseWriter, r *http.Request, what, sessionHash string, userID int64) (memory.Session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" || subtle.ConstantTimeCompare([]byte(memory.HashToken(c.Value)), []byte(sessionHash)) != 1 {
		a.failLogin(w, r, http.StatusForbidden, what+": not the session that pressed")
		return memory.Session{}, false
	}
	sess, err := a.Sessions.TouchSession(r.Context(), c.Value, a.now(), SessionTTL)
	if err != nil || sess.UserID != userID || a.IsHuman == nil || !a.IsHuman(sess.UserID) {
		a.failLogin(w, r, http.StatusForbidden, what+": session gone or not a human")
		return memory.Session{}, false
	}
	return sess, true
}

// labelAs checks the token is the session's person, then adds
// loop:ready to each issue as them, stopping at the first GitHub refuses.
func (a *Auth) labelAs(ctx context.Context, token string, p pendingApproval) ([]int, error) {
	id, _, err := a.user(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("%w: reading the user: %v", errNotApproved, err)
	}
	if id != p.userID {
		return nil, fmt.Errorf("%w: GitHub signed in user %d, not %d", errNotApproved, id, p.userID)
	}
	var labeled []int
	for _, n := range p.numbers {
		if err := a.addLabel(ctx, token, p.repo, n, loop.LabelReady); err != nil {
			return labeled, fmt.Errorf("%w: #%d: %v", errNotApproved, n, err)
		}
		labeled = append(labeled, n)
	}
	return labeled, nil
}

// maxIssueBody is GitHub's limit on an issue body, in characters.
const maxIssueBody = 65536

// answerBlock is what an answer adds to the end of an issue body: a
// heading naming who answered, then their answer: their words as they
// wrote them, or, from the answer form (#163), each of intake's questions
// with the choice they picked or the words they typed under it.
func answerBlock(login, answer string) string {
	return "\n\n## Answer from " + login + " (chuck dashboard)\n\n" + answer + "\n"
}

// feedbackBlock is the comment feedback on a held PR posts: a heading
// naming who sent it back, then their words as they wrote them. Builders
// read it by its author, never by the heading, which anyone could write.
func feedbackBlock(login, feedback string) string {
	return "### Changes requested by " + login + " (chuck dashboard)\n\n" + feedback + "\n"
}

// feedbackAs checks the token is the session's person and that the PR is
// still held, then posts their feedback on it as them.
func (a *Auth) feedbackAs(ctx context.Context, token string, p pendingApproval) ([]int, error) {
	if err := a.samePerson(ctx, token, p); err != nil {
		return nil, err
	}
	if len(p.numbers) != 1 {
		return nil, fmt.Errorf("%w: feedback is for one PR", errNotApproved)
	}
	if err := checkStill(ctx, p); err != nil {
		return nil, err
	}
	n := p.numbers[0]
	path := "/repos/" + url.PathEscape(p.repo.Owner) + "/" + url.PathEscape(p.repo.Name) + "/issues/" + strconv.Itoa(n) + "/comments"
	if err := a.callAs(ctx, token, http.MethodPost, path, map[string]string{"body": feedbackBlock(p.login, p.answer)}, nil); err != nil {
		return nil, fmt.Errorf("%w: #%d: %v", errNotApproved, n, err)
	}
	return []int{n}, nil
}

// approveReviewBody is the body of the review Approve merge submits.
const approveReviewBody = "Approved in the chuck dashboard."

// reviewAs checks the token is the session's person and that the PR is
// still held on the same reviewed head, then approves that exact commit
// as them. GitHub records the review against commit_id, so it can never
// approve a head the card did not show.
func (a *Auth) reviewAs(ctx context.Context, token string, p pendingApproval) ([]int, error) {
	if err := a.samePerson(ctx, token, p); err != nil {
		return nil, err
	}
	if len(p.numbers) != 1 {
		return nil, fmt.Errorf("%w: a merge approval is for one PR", errNotApproved)
	}
	if err := checkStill(ctx, p); err != nil {
		return nil, err
	}
	n := p.numbers[0]
	pr := "/repos/" + url.PathEscape(p.repo.Owner) + "/" + url.PathEscape(p.repo.Name) + "/pulls/" + strconv.Itoa(n)
	// chuck's store can lag GitHub (a push whose delivery is not in yet),
	// so the head is read from GitHub too, just before the review.
	var live struct {
		State string `json:"state"`
		Head  struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := a.callAs(ctx, token, http.MethodGet, pr, nil, &live); err != nil {
		return nil, fmt.Errorf("%w: reading #%d: %v", errNotApproved, n, err)
	}
	if live.State != "open" || live.Head.SHA != p.mergeSHA {
		return nil, errMovedOn
	}
	path := pr + "/reviews"
	in := map[string]string{"commit_id": p.mergeSHA, "event": "APPROVE", "body": approveReviewBody}
	if err := a.callAs(ctx, token, http.MethodPost, path, in, nil); err != nil {
		return nil, fmt.Errorf("%w: #%d: %v", errNotApproved, n, err)
	}
	return []int{n}, nil
}

// samePerson checks GitHub signs the token in as the person who pressed.
func (a *Auth) samePerson(ctx context.Context, token string, p pendingApproval) error {
	id, _, err := a.user(ctx, token)
	if err != nil {
		return fmt.Errorf("%w: reading the user: %v", errNotApproved, err)
	}
	if id != p.userID {
		return fmt.Errorf("%w: GitHub signed in user %d, not %d", errNotApproved, id, p.userID)
	}
	return nil
}

// checkStill asks p's still, if it has one, whether the item still takes
// what was pressed: errMovedOn if not.
func checkStill(ctx context.Context, p pendingApproval) error {
	if p.still == nil {
		return nil
	}
	if err := p.still(ctx); err != nil {
		if errors.Is(err, errMovedOn) {
			return err
		}
		return fmt.Errorf("%w: checking the item again: %v", errNotApproved, err)
	}
	return nil
}

// answerAs checks the token is the session's person, then appends their
// answer to the issue's body as them. The body is read with the same
// token just before, so an edit made in between is kept unless it lands
// in that moment.
func (a *Auth) answerAs(ctx context.Context, token string, p pendingApproval) ([]int, error) {
	id, _, err := a.user(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("%w: reading the user: %v", errNotApproved, err)
	}
	if id != p.userID {
		return nil, fmt.Errorf("%w: GitHub signed in user %d, not %d", errNotApproved, id, p.userID)
	}
	if len(p.numbers) != 1 {
		return nil, fmt.Errorf("%w: an answer is for one issue", errNotApproved)
	}
	if p.still != nil {
		if err := p.still(ctx); err != nil {
			if errors.Is(err, errMovedOn) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: checking the item again: %v", errNotApproved, err)
		}
	}
	n := p.numbers[0]
	path := "/repos/" + url.PathEscape(p.repo.Owner) + "/" + url.PathEscape(p.repo.Name) + "/issues/" + strconv.Itoa(n)
	var is struct {
		Body *string `json:"body"`
	}
	if err := a.callAs(ctx, token, http.MethodGet, path, nil, &is); err != nil {
		return nil, fmt.Errorf("%w: #%d: %v", errNotApproved, n, err)
	}
	body := ""
	if is.Body != nil {
		body = *is.Body
	}
	body += answerBlock(p.login, p.answer)
	if utf8.RuneCountInString(body) > maxIssueBody {
		return nil, fmt.Errorf("%w: #%d: the body would pass GitHub's limit", errNotApproved, n)
	}
	if err := a.callAs(ctx, token, http.MethodPatch, path, map[string]string{"body": body}, nil); err != nil {
		return nil, fmt.Errorf("%w: #%d: %v", errNotApproved, n, err)
	}
	return []int{n}, nil
}

// callAs makes one GitHub call with a person's token, following no
// redirect, and decodes at most 1 MiB of a 200 answer into out (a POST
// may answer 201).
func (a *Auth) callAs(ctx context.Context, token, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.apiURL()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.noRedirects().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	lim := io.LimitReader(resp.Body, 1<<20)
	// A comment answers 201 Created; everything else here answers 200.
	if resp.StatusCode != http.StatusOK && (method != http.MethodPost || resp.StatusCode != http.StatusCreated) {
		_, _ = io.Copy(io.Discard, lim)
		return fmt.Errorf("%s %s: status %d", method, path, resp.StatusCode)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, lim)
		return nil
	}
	return json.NewDecoder(lim).Decode(out)
}

// noRedirects is the client for calls made with a person's token: a
// redirected write would turn into a read, or carry the token elsewhere.
func (a *Auth) noRedirects() *http.Client {
	c := *a.client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func (a *Auth) addLabel(ctx context.Context, token string, rp memory.Repo, n int, label string) error {
	body, _ := json.Marshal(map[string][]string{"labels": {label}})
	path := "/repos/" + url.PathEscape(rp.Owner) + "/" + url.PathEscape(rp.Name) + "/issues/" + strconv.Itoa(n) + "/labels"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL()+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.noRedirects().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s: status %d", path, resp.StatusCode)
	}
	return nil
}

// revoke ends the token at once rather than leaving it to expire. A
// failure is logged and changes nothing else: the token was only ever in
// this request's memory.
func (a *Auth) revoke(ctx context.Context, token string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"access_token": token})
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		a.apiURL()+"/applications/"+url.PathEscape(a.ClientID)+"/token", bytes.NewReader(body))
	if err != nil {
		a.Log.Warn("approval: revoking the sign-in token failed", "err", err.Error())
		return
	}
	req.SetBasicAuth(a.ClientID, a.ClientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.noRedirects().Do(req)
	if err != nil {
		a.Log.Warn("approval: revoking the sign-in token failed", "err", err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		a.Log.Warn("approval: revoking the sign-in token failed", "status", resp.StatusCode)
	}
}
