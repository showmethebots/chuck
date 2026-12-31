package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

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
	// powersBytes bounds what those files hold together.
	powersBytes = 4 << 20
	// powersTime ends a tick's scans once they have taken this long
	// together, whatever they answered: the engine waits for them with its
	// lock held. The next tick goes on.
	powersTime = 20 * time.Second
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
	ch, err := readCharter(ctx, rc)
	if err != nil {
		e.Log.Warn("powers: read charter", "repo", name, "err", err.Error())
		return
	}
	scans := 0
	for _, it := range prs {
		if scans >= powersScans || e.powersSpent >= powersTime || ctx.Err() != nil {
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
		if ok && prev.CharterSHA == ch.sha && prev.Scanner == powers.Version {
			continue
		}
		scans++
		in, err := e.powersInput(ctx, rc, pr)
		if err != nil {
			// Nothing is saved, so the next tick reads it again.
			e.Log.Warn("powers: read PR files", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		in.Charter, in.CharterSHA, in.CharterUnread = ch.content, ch.sha, ch.unread
		began := e.now()
		rep, err := e.Scan(ctx, in)
		e.powersSpent += e.now().Sub(began)
		if err != nil {
			e.Log.Warn("powers: scan", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		if rep.Ended != "" {
			e.Log.Warn("powers: the check died", "repo", name, "number", it.Number, "head", pr.Head.SHA, "how", rep.Ended)
		}
		b, err := json.Marshal(rep)
		if err != nil {
			e.Log.Error("powers: encode report", "item", it.ID, "err", err.Error())
			continue
		}
		if err := e.Store.SavePowers(ctx, memory.Powers{ItemID: it.ID, HeadSHA: pr.Head.SHA, CharterSHA: ch.sha,
			Scanner: powers.Version, Verdict: string(rep.Verdict), ReportJSON: string(b), CheckedAt: e.now()}); err != nil {
			e.Log.Error("powers: store report", "item", it.ID, "err", err.Error())
			continue
		}
		e.Log.Info("powers: scanned", "repo", name, "number", it.Number, "head", pr.Head.SHA, "verdict", string(rep.Verdict), "findings", len(rep.Findings))
		if rep.Ended != "" {
			return // it may have used up its time; the tick has more to do
		}
	}
}

// charterAt is a repo's charter on its default branch.
type charterAt struct {
	content []byte
	// sha is its blob, "" when there is no charter, and notAFile when
	// there is one that is not a plain file, so each is judged apart.
	sha string
	// unread is why a charter that is there could not be read.
	unread string
}

const notAFile = "not-a-file"

func readCharter(ctx context.Context, rc *repoCtx) (*charterAt, error) {
	blob, err := rc.api.ReadSmallFile(ctx, powers.CharterPath, rc.row.DefaultBranch)
	switch {
	case errors.Is(err, github.ErrNotFound):
		return &charterAt{}, nil
	case errors.Is(err, github.ErrTooLarge):
		return &charterAt{sha: blob.SHA, unread: "the charter is over 1 MB"}, nil
	case errors.Is(err, github.ErrNotAFile):
		return &charterAt{sha: notAFile, unread: "the charter is a link or a folder, not a plain file"}, nil
	case err != nil:
		return nil, err
	}
	return &charterAt{content: blob.Content, sha: blob.SHA}, nil
}

// powersInput reads what the check judges of a PR: its files and their
// patches, and each manifest whole at the merge base (what the patches are
// against) and the head. A read that fails is an error, so no report is
// saved and the next tick tries again; only the scan's own limits are
// written into the report.
func (e *Engine) powersInput(ctx context.Context, rc *repoCtx, pr github.PR) (powers.Input, error) {
	var in powers.Input
	files, err := rc.api.PRFiles(ctx, pr.Number)
	if err == nil || errors.Is(err, github.ErrTooManyFiles) {
		// GitHub lists a PR's files by its number, not by a commit: after a
		// push they are another head's, and would be saved under this one.
		now, again := rc.api.PullRequest(ctx, pr.Number)
		if again != nil {
			return in, again
		}
		if now.Head.SHA != pr.Head.SHA || now.Base.Ref != pr.Base.Ref {
			return in, errors.New("the PR moved while its files were read")
		}
	}
	switch {
	case errors.Is(err, github.ErrTooManyFiles):
		// A partial list cannot clear a PR: the report says so.
		in.TooManyFiles = true
		return in, nil
	case err != nil:
		return in, err
	}
	read, size, mergeBase := 0, 0, ""
	for _, f := range files {
		in.Changes = append(in.Changes, powers.Change{Path: f.Name, PreviousPath: f.PreviousName, Status: f.Status, Patch: f.Patch, Lines: f.Changes})
		if !powers.IsManifest(f.Name) {
			continue
		}
		m := powers.Manifest{Path: f.Name}
		if read++; read > powersManifests || size > powersBytes || pr.Base.SHA == "" {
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
		var baseNote, headNote string
		if m.Base, m.BaseMissing, baseNote, err = e.readAt(ctx, rc, basePath, mergeBase, f.Status == "added"); err != nil {
			return in, err
		}
		if m.Head, m.HeadMissing, headNote, err = e.readAt(ctx, rc, f.Name, pr.Head.SHA, f.Status == "removed"); err != nil {
			return in, err
		}
		switch {
		case baseNote == "too large" || headNote == "too large":
			m.TooLarge = true
		case baseNote != "" || headNote != "":
			m.Err = "not a plain file"
		}
		size += len(m.Base) + len(m.Head)
		in.Manifests = append(in.Manifests, m)
	}
	return in, nil
}

// readAt reads a small file at a commit. A file GitHub says is not there,
// or one the PR's status says is not there, is missing, not an error. One
// GitHub would not return inline ("too large") or that is not a plain file
// (a symlink, a directory) is named, not fetched: asking again would not
// change it, so it is part of the report, never a retry.
func (e *Engine) readAt(ctx context.Context, rc *repoCtx, path, ref string, absent bool) (content []byte, missing bool, unread string, err error) {
	if absent {
		return nil, true, "", nil
	}
	blob, err := rc.api.ReadSmallFile(ctx, path, ref)
	switch {
	case errors.Is(err, github.ErrNotFound):
		return nil, true, "", nil
	case errors.Is(err, github.ErrTooLarge):
		return nil, false, "too large", nil
	case errors.Is(err, github.ErrNotAFile):
		return nil, false, "not a plain file", nil
	case err != nil:
		return nil, false, "", err
	}
	return blob.Content, false, "", nil
}
