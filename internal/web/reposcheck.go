package web

// The Repos page's doctor results (#140). The page renders only from what
// chuck saved. Refresh is what reads GitHub: a step-up sign-in to
// chuck-setup (setupstepup.go), one read of every repo that sign-in sees,
// and the token revoked.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp"
)

// saveTimeout bounds saving a refresh, which runs even when the reading
// was cut off.
const saveTimeout = 30 * time.Second

var errRefreshUnfinished = errors.New("the refresh did not finish: GitHub could not be read")

// setupReader is a doctor.Reader over the person's chuck-setup sign-in.
type setupReader struct{ c *setupapp.Client }

func (r setupReader) Get(ctx context.Context, path string) ([]byte, error) {
	var raw json.RawMessage
	err := r.c.Do(ctx, http.MethodGet, path, nil, &raw)
	var ae *setupapp.APIError
	if errors.As(err, &ae) {
		status := ae.Status
		// GitHub answers some rate limits with 403, which would otherwise
		// read as something the sign-in may not see.
		if status == http.StatusForbidden && strings.Contains(strings.ToLower(ae.Message), "rate limit") {
			status = http.StatusTooManyRequests
		}
		return nil, &doctor.StatusError{Status: status, Path: path}
	}
	return raw, err
}

// canRefresh reports whether the Refresh button works.
func (p *Pages) canRefresh() bool { return p.auth != nil && p.auth.Setup != nil }

// refreshRepos is the Refresh button.
func (p *Pages) refreshRepos(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	opt := p.Survey
	opt.CodeOwner = sess.Login
	userID := sess.UserID
	// The apply and the answer to it run one after the other, in the
	// callback's goroutine.
	read := false
	p.auth.BeginSetup(w, r, func(ctx context.Context, c *setupapp.Client) error {
		err := p.readRepos(ctx, setupReader{c}, userID, opt)
		read = err == nil
		return err
	}, func(w http.ResponseWriter, r *http.Request, err error) {
		refreshed(w, r, read, err)
	})
}

// readRepos reads every repo through rd and saves the result for userID.
func (p *Pages) readRepos(ctx context.Context, rd doctor.Reader, userID int64, opt doctor.SurveyOptions) error {
	survey := doctor.ReadAll(ctx, rd, opt)
	var checks []memory.RepoCheck
	for _, s := range survey.Repos {
		c, err := checkOf(s)
		if err != nil {
			return err
		}
		checks = append(checks, c)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := p.Store.SaveRepoChecks(sctx, userID, checks, survey.Finished(), p.now()); err != nil {
		return err
	}
	if !survey.Finished() {
		return errors.Join(errRefreshUnfinished, survey.ListErr)
	}
	return nil
}

// checkOf is what is saved of one repo's reading.
func checkOf(s doctor.Seen) (memory.RepoCheck, error) {
	c := memory.RepoCheck{Owner: s.Owner, Name: s.Name, Result: memory.CheckUnread}
	rep := s.Report
	if rep == nil {
		return c, nil
	}
	b, err := json.Marshal(rep)
	if err != nil {
		return c, err
	}
	c.MergeGate, c.LoopState, c.Builders = s.MergeGate, rep.Loop, rep.Builders
	c.Result, c.Report = overall(rep), string(b)
	if s.RootFiles != nil {
		c.Stack = string(preset.Guess(s.RootFiles))
	}
	return c, nil
}

// overall is a report's one result.
func overall(rep *doctor.Report) string {
	switch {
	case rep.Misses() > 0:
		return doctor.Miss
	case rep.Reviews() > 0:
		return doctor.Review
	}
	return doctor.Pass
}

// refreshed sends the browser back to the Repos page, saying how the
// refresh went. read says every repo was read and saved: without that the
// refresh did not finish, whatever else err holds.
func refreshed(w http.ResponseWriter, r *http.Request, read bool, err error) {
	q := url.Values{}
	if !read {
		q.Set("refresh", "failed")
	}
	if errors.Is(err, setupapp.ErrNotRevoked) {
		q.Set("revoke", "failed")
	}
	to := "/repos"
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// checkCells is what a repo's row on /repos says of its saved check.
type checkCells struct {
	Gate, Builder string
	// Result is "pass", "miss", "review", memory.CheckUnread, or "" when
	// there is no saved check.
	Result    string
	CheckedAt time.Time
	// SetUp is a repo whose saved read shows a loop.json chuck accepts and
	// a merge gate, so /repos offers it no Set up link.
	SetUp bool
}

func cellsFor(c memory.RepoCheck) checkCells {
	out := checkCells{Result: c.Result, CheckedAt: c.CheckedAt}
	if c.Result == memory.CheckUnread {
		return out
	}
	out.SetUp = c.LoopState == doctor.LoopParsed && c.MergeGate != ""
	out.Gate = c.MergeGate
	if out.Gate == "" {
		out.Gate = "not set"
	}
	switch {
	case c.LoopState == doctor.LoopInvalid:
		out.Builder = "unknown: loop.json is invalid"
	case len(c.Builders) == 0:
		out.Builder = "none"
	default:
		out.Builder = strings.Join(c.Builders, ", ")
	}
	return out
}

// doctorPage is doctor's full table from the person's last refresh.
func (p *Pages) doctorPage(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	c, err := p.Store.RepoCheck(r.Context(), sess.UserID, r.PathValue("owner"), r.PathValue("repo"))
	if err != nil {
		p.fail(w, r, err)
		return
	}
	if c.Result == memory.CheckUnread {
		http.NotFound(w, r)
		return
	}
	var rep doctor.Report
	if err := json.Unmarshal([]byte(c.Report), &rep); err != nil {
		p.fail(w, r, err)
		return
	}
	p.render(w, r, "doctor", c.Owner+"/"+c.Name+" doctor", map[string]any{"Check": c, "Rows": rep.Rows})
}
