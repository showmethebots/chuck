package engine

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/powers"
)

// The powers check (#196) runs in shadow: each tick it scans the open PRs
// whose head it has not judged against the charter on the default branch,
// and stores the report for the dashboard. It moves no state, sets no
// status and posts nothing, and no input to loop.Transition carries it.

// powersScans bounds one tick's scans for a repo, and powersManifests the
// files one scan reads whole (each at base and head).
const (
	powersScans     = 10
	powersManifests = 20
)

// syncPowers scans the open PRs of a repo whose current head has no report
// for the charter as it is now.
func (e *Engine) syncPowers(ctx context.Context, rc *repoCtx, items []memory.Item) {
	var prs []memory.Item
	for _, it := range items {
		if it.Kind == memory.KindPR && !loop.State(it.State).Terminal() {
			prs = append(prs, it)
		}
	}
	if len(prs) == 0 {
		return
	}
	name := rc.loop.FullName
	var charter []byte
	charterSHA := ""
	switch blob, err := rc.api.ReadFile(ctx, powers.CharterPath, rc.row.DefaultBranch); {
	case errors.Is(err, github.ErrNotFound):
	case err != nil:
		e.Log.Warn("powers: read charter", "repo", name, "err", err.Error())
		return
	default:
		charter, charterSHA = blob.Content, blob.SHA
	}
	scans := 0
	for _, it := range prs {
		if scans >= powersScans || ctx.Err() != nil {
			return
		}
		pr, err := rc.api.PullRequest(ctx, it.Number)
		if err != nil {
			e.Log.Warn("powers: read PR", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		if pr.State != "open" || pr.Head.SHA == "" {
			continue
		}
		prev, ok, err := e.Store.PowersOf(ctx, it.ID, pr.Head.SHA)
		if err != nil {
			e.Log.Error("powers: read report", "item", it.ID, "err", err.Error())
			continue
		}
		if ok && prev.CharterSHA == charterSHA && prev.Scanner == powers.Version {
			continue
		}
		scans++
		in, err := e.powersInput(ctx, rc, pr)
		if err != nil {
			e.Log.Warn("powers: read PR files", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		in.Charter, in.CharterSHA = charter, charterSHA
		rep := powers.Scan(in)
		b, err := json.Marshal(rep)
		if err != nil {
			e.Log.Error("powers: encode report", "item", it.ID, "err", err.Error())
			continue
		}
		if err := e.Store.SavePowers(ctx, memory.Powers{ItemID: it.ID, HeadSHA: pr.Head.SHA, CharterSHA: charterSHA,
			Scanner: powers.Version, Verdict: string(rep.Verdict), ReportJSON: string(b), CheckedAt: e.now()}); err != nil {
			e.Log.Error("powers: store report", "item", it.ID, "err", err.Error())
			continue
		}
		e.Log.Info("powers: scanned", "repo", name, "number", it.Number, "head", pr.Head.SHA, "verdict", string(rep.Verdict), "findings", len(rep.Findings))
	}
}

// powersInput reads what the check judges of a PR: its files and their
// patches, and each manifest whole at the base and the head.
func (e *Engine) powersInput(ctx context.Context, rc *repoCtx, pr github.PR) (powers.Input, error) {
	var in powers.Input
	files, err := rc.api.PRFiles(ctx, pr.Number)
	switch {
	case errors.Is(err, github.ErrTooManyFiles):
		// A partial list cannot clear a PR: the report says so.
		in.TooManyFiles = true
		return in, nil
	case err != nil:
		return in, err
	}
	read := 0
	for _, f := range files {
		in.Changes = append(in.Changes, powers.Change{Path: f.Name, PreviousPath: f.PreviousName, Status: f.Status, Patch: f.Patch})
		if !powers.IsManifest(f.Name) {
			continue
		}
		m := powers.Manifest{Path: f.Name}
		if read++; read > powersManifests || pr.Base.SHA == "" {
			m.Err = "not read"
			in.Manifests = append(in.Manifests, m)
			continue
		}
		var errs []error
		basePath := f.Name
		if f.PreviousName != "" {
			basePath = f.PreviousName
		}
		m.Base, m.BaseMissing, err = e.readAt(ctx, rc, basePath, pr.Base.SHA, f.Status == "added")
		errs = append(errs, err)
		m.Head, m.HeadMissing, err = e.readAt(ctx, rc, f.Name, pr.Head.SHA, f.Status == "removed")
		errs = append(errs, err)
		if err := errors.Join(errs...); err != nil {
			m.Err = err.Error()
		}
		in.Manifests = append(in.Manifests, m)
	}
	return in, nil
}

// readAt reads a file at a commit. A file GitHub says is not there, or one
// the PR's status says is not there, is missing, not an error.
func (e *Engine) readAt(ctx context.Context, rc *repoCtx, path, ref string, absent bool) ([]byte, bool, error) {
	if absent {
		return nil, true, nil
	}
	blob, err := rc.api.ReadFile(ctx, path, ref)
	if errors.Is(err, github.ErrNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return blob.Content, false, nil
}
