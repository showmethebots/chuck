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
	charterTooLarge := false
	switch blob, err := rc.api.ReadSmallFile(ctx, powers.CharterPath, rc.row.DefaultBranch); {
	case errors.Is(err, github.ErrNotFound):
	case errors.Is(err, github.ErrTooLarge):
		charterTooLarge, charterSHA = true, blob.SHA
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
			// Nothing is saved, so the next tick reads it again.
			e.Log.Warn("powers: read PR files", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		in.Charter, in.CharterSHA, in.CharterTooLarge = charter, charterSHA, charterTooLarge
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
// patches, and each manifest whole at the merge base (what the patches are
// against) and the head. A read that fails is an error, so no report is
// saved and the next tick tries again; only the scan's own limits are
// written into the report.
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
	read, mergeBase := 0, ""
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
		if mergeBase == "" {
			if mergeBase, err = rc.api.MergeBase(ctx, pr.Base.SHA, pr.Head.SHA); err != nil {
				return in, err
			}
		}
		basePath := f.Name
		if f.PreviousName != "" {
			basePath = f.PreviousName
		}
		var big bool
		if m.Base, m.BaseMissing, big, err = e.readAt(ctx, rc, basePath, mergeBase, f.Status == "added"); err != nil {
			return in, err
		}
		m.TooLarge = big
		if m.Head, m.HeadMissing, big, err = e.readAt(ctx, rc, f.Name, pr.Head.SHA, f.Status == "removed"); err != nil {
			return in, err
		}
		m.TooLarge = m.TooLarge || big
		in.Manifests = append(in.Manifests, m)
	}
	return in, nil
}

// readAt reads a small file at a commit. A file GitHub says is not there,
// or one the PR's status says is not there, is missing, not an error; one
// GitHub would not return inline is too large, and is not fetched.
func (e *Engine) readAt(ctx context.Context, rc *repoCtx, path, ref string, absent bool) (content []byte, missing, tooLarge bool, err error) {
	if absent {
		return nil, true, false, nil
	}
	blob, err := rc.api.ReadSmallFile(ctx, path, ref)
	switch {
	case errors.Is(err, github.ErrNotFound):
		return nil, true, false, nil
	case errors.Is(err, github.ErrTooLarge):
		return nil, false, true, nil
	case err != nil:
		return nil, false, false, err
	}
	return blob.Content, false, false, nil
}
