package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// chuck runs doctor on a repo before it assigns an issue there, and assigns
// nothing while a check misses (#168). It reads with its App's own token, so
// what that App has no permission to read is "not checked" and holds
// nothing; any other read that fails is a miss, until a later tick reads it.

const (
	// doctorTTL is how long one result serves other inputs: long enough for
	// the items of one tick and a burst of deliveries, short enough that an
	// approval is decided on the repo as it is.
	doctorTTL = 2 * time.Minute
	// doctorTimeout bounds one run. The engine holds its lock meanwhile, and
	// a dashboard press may be waiting on it. What is unread by then misses.
	doctorTimeout = 30 * time.Second
)

type doctorCheck struct {
	result    *loop.DoctorResult
	configSHA string
	at        time.Time
}

// doctorResult is doctor's word on the repo: the last one if it is recent
// and fresh is false, else a new run, saved for the repo's page. It is nil,
// which assigns nothing, when the input ended before doctor did.
func (e *Engine) doctorResult(ctx context.Context, rc *repoCtx, fresh bool) *loop.DoctorResult {
	now := e.now()
	if c, ok := e.doctorChecks[rc.row.ID]; ok && !fresh && c.configSHA == rc.row.ConfigSHA {
		if age := now.Sub(c.at); age >= 0 && age < doctorTTL {
			return c.result
		}
	}
	rctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	rep := doctor.Run(rctx, doctorReader{rc.api}, doctor.Options{
		Owner: rc.row.Owner, Repo: rc.row.Name, CodeOwner: e.CodeOwner,
		ChuckAppID: e.ChuckAppIDs[strings.ToLower(rc.row.AppOwner)],
		Chuck:      &config.Chuck{Builders: e.Builders}, Server: true,
	})
	if ctx.Err() != nil {
		// The input ended mid-read (a dashboard request closed): its
		// failures say nothing about the repo.
		return nil
	}
	res := &loop.DoctorResult{}
	for _, row := range rep.Rows {
		if row.Status == doctor.Miss {
			res.Misses = append(res.Misses, row.Check)
		}
	}
	prev, known := e.doctorChecks[rc.row.ID]
	e.doctorChecks[rc.row.ID] = doctorCheck{result: res, configSHA: rc.row.ConfigSHA, at: now}
	was, is := "", strings.Join(res.Misses, ", ")
	if known {
		was = strings.Join(prev.result.Misses, ", ")
	}
	switch {
	case is != "" && is != was:
		e.Log.Warn("doctor misses; nothing is assigned here", "repo", rc.loop.FullName, "misses", is)
	case is == "" && was != "":
		e.Log.Info("doctor passes again", "repo", rc.loop.FullName)
	}
	b, err := json.Marshal(rep)
	if err == nil {
		err = e.Store.SaveDoctor(ctx, memory.Doctor{RepoID: rc.row.ID, ReportJSON: string(b), CheckedAt: now})
	}
	if err != nil {
		e.Log.Error("doctor: store report", "repo", rc.loop.FullName, "err", err.Error())
	}
	return res
}

// doctorReader is doctor's Reader on chuck's App token.
type doctorReader struct{ api RepoAPI }

func (r doctorReader) Get(ctx context.Context, path string) ([]byte, error) {
	b, err := r.api.Get(ctx, path)
	var ae *github.APIError
	if errors.As(err, &ae) {
		return nil, &doctor.StatusError{Status: ae.Status, Path: path, NoPermission: noPermission(ae)}
	}
	return b, err
}

// noPermission says whether GitHub refused a read because chuck's App does
// not hold the permission. Its words are the only sign: a rate limit, an
// organization's rules and a plan's limits are 403s too, and none of those
// may pass for a check the server does not make.
func noPermission(e *github.APIError) bool {
	return e.Status == http.StatusForbidden && strings.HasPrefix(e.Message, "Resource not accessible by integration")
}
