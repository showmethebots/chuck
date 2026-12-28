package engine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/openai"
	"github.com/showmethebots/chuck/internal/powers"
	"github.com/showmethebots/chuck/internal/warden"
)

// The warden (#200) runs in shadow, in a loop of its own: it judges the
// open PRs that change the kernel and stores a report for the dashboard. It
// moves no state, sets no status and posts nothing, and it never takes
// e.mu, so a slow review cannot hold up the delivery loop.

// Reviewer is the warden's model. *openai.Client implements it.
type Reviewer interface {
	Ask(ctx context.Context, r openai.Request) (openai.Answer, error)
}

const (
	// wardenEvery is how often the warden looks for new heads.
	wardenEvery = 10 * time.Minute
	// wardenFiles bounds the kernel files one review reads whole.
	wardenFiles = 60
	// wardenBytes bounds what those files hold together: chuck has 512 MB,
	// and a review can take far less than this anyway.
	wardenBytes = 8 << 20
	// wardenOutput bounds a review's reasoning and answer, in tokens.
	wardenOutput = 16000
	// wardenCalls bounds the paid calls for one head, and wardenRetry is
	// the wait before a failed one is tried again.
	wardenCalls = 3
	wardenRetry = time.Hour
	// wardenCapRetry is the wait before a review the cap refused is tried
	// again.
	wardenCapRetry = 24 * time.Hour
	// wardenSettle is how long after a merge its checks may still appear,
	// and wardenGiveUp how long chuck waits for them to finish.
	wardenSettle = 30 * time.Minute
	wardenGiveUp = 7 * 24 * time.Hour
)

// What followed a judged change.
const (
	afterGreen    = "green"
	afterRed      = "red"
	afterClosed   = "closed"
	afterUnjudged = "unjudged"
	afterUnknown  = "unknown"
)

// RunWarden runs the warden until ctx ends.
func (e *Engine) RunWarden(ctx context.Context) {
	e.init()
	t := time.NewTicker(wardenEvery)
	defer t.Stop()
	for {
		e.WardenOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// WardenOnce judges every repo's open PRs that have no report for their
// head, and records what followed the ones that merged.
func (e *Engine) WardenOnce(ctx context.Context) {
	e.init()
	repos, err := e.Store.Repos(ctx)
	if err != nil {
		e.Log.Error("warden: list repos", "err", err.Error())
		return
	}
	for _, row := range repos {
		if ctx.Err() != nil {
			return
		}
		if !row.Enabled {
			continue
		}
		api, err := e.GitHub.Repo(row)
		if err != nil {
			e.Log.Error("warden: open repo", "repo", row.Owner+"/"+row.Name, "err", err.Error())
			continue
		}
		e.wardenRepo(ctx, &repoCtx{row: row, api: api, loop: loop.Repo{FullName: row.Owner + "/" + row.Name}})
	}
}

// charterAt is a repo's charter on its default branch.
type charterAt struct {
	content  []byte
	sha      string
	tooLarge bool
}

func (e *Engine) wardenRepo(ctx context.Context, rc *repoCtx) {
	name := rc.loop.FullName
	items, err := e.Store.Items(ctx, rc.row.ID)
	if err != nil {
		e.Log.Error("warden: list items", "repo", name, "err", err.Error())
		return
	}
	pending, err := e.Store.WardenPending(ctx, rc.row.ID)
	if err != nil {
		e.Log.Error("warden: list reports", "repo", name, "err", err.Error())
		return
	}
	var ch *charterAt
	for _, it := range items {
		if it.Kind != memory.KindPR || ctx.Err() != nil {
			continue
		}
		judged, waiting := pending[it.ID]
		if loop.State(it.State).Terminal() && !waiting {
			delete(e.wardenOutside, it.ID)
			continue
		}
		pr, err := rc.api.PullRequest(ctx, it.Number)
		if err != nil {
			e.Log.Warn("warden: read PR", "repo", name, "number", it.Number, "err", err.Error())
			continue
		}
		if pr.State != "open" {
			if waiting {
				err = e.wardenAfter(ctx, rc, it, judged, pr)
			}
		} else {
			if ch == nil {
				if ch, err = readCharter(ctx, rc); err != nil {
					e.Log.Warn("warden: read charter", "repo", name, "err", err.Error())
					return
				}
			}
			err = e.wardenReview(ctx, rc, it, pr, ch)
		}
		if err != nil {
			// Nothing was saved for it, so the next pass tries again.
			e.Log.Warn("warden: judge PR", "repo", name, "number", it.Number, "err", err.Error())
		}
	}
}

func readCharter(ctx context.Context, rc *repoCtx) (*charterAt, error) {
	blob, err := rc.api.ReadSmallFile(ctx, powers.CharterPath, rc.row.DefaultBranch)
	switch {
	case errors.Is(err, github.ErrNotFound):
		return &charterAt{}, nil
	case errors.Is(err, github.ErrTooLarge):
		return &charterAt{sha: blob.SHA, tooLarge: true}, nil
	case err != nil:
		return nil, err
	}
	return &charterAt{content: blob.Content, sha: blob.SHA}, nil
}

// wardenReview judges one head of a PR, unless it already has.
func (e *Engine) wardenReview(ctx context.Context, rc *repoCtx, it memory.Item, pr github.PR, ch *charterAt) error {
	if pr.Head.SHA == "" {
		return nil
	}
	read := pr.Head.SHA + " " + pr.Base.Ref + " " + ch.sha
	if e.wardenOutside[it.ID] == read {
		return nil
	}
	prev, had, err := e.Store.WardenOf(ctx, it.ID, pr.Head.SHA)
	if err != nil {
		return err
	}
	if had && prev.Version == warden.Version && warden.ModelState(prev.ModelState) == warden.ModelJudging && prev.CheckedAt.Before(e.started) {
		return nil // an earlier chuck stopped in the middle of it
	}
	same := had && prev.BaseRef == pr.Base.Ref && prev.CharterSHA == ch.sha && prev.Version == warden.Version
	if same && !e.wardenAgain(prev) {
		return nil
	}
	pin, err := e.powersInput(ctx, rc, pr)
	if err != nil {
		return err
	}
	pin.Charter, pin.CharterSHA, pin.CharterTooLarge = ch.content, ch.sha, ch.tooLarge
	kernel := warden.KernelChanges(ch.content, pin.Changes)
	if len(kernel) == 0 && !pin.TooManyFiles {
		// A report on an earlier head no longer says anything of this PR.
		if _, judged, err := e.Store.LatestWarden(ctx, it.ID); err != nil {
			return err
		} else if judged {
			rec := memory.Warden{ItemID: it.ID, HeadSHA: pr.Head.SHA, BaseRef: pr.Base.Ref, CharterSHA: ch.sha, Version: warden.Version, CostUSD: prev.CostUSD}
			if err := e.saveWarden(ctx, rec, warden.Report{Version: warden.Version, Verdict: warden.Outside, Model: warden.ModelSkipped}); err != nil {
				return err
			}
		}
		e.wardenOutside[it.ID] = read
		return nil
	}
	in, err := e.wardenInput(ctx, rc, pr, pin, kernel)
	if err != nil {
		return err
	}
	rec := memory.Warden{ItemID: it.ID, HeadSHA: pr.Head.SHA, BaseRef: pr.Base.Ref, CharterSHA: ch.sha, Version: warden.Version}
	if had {
		rec.CostUSD = prev.CostUSD
	}
	if same {
		rec.Calls = prev.Calls
	}
	// The rules read files a builder wrote. Should one ever bring chuck down,
	// this row keeps the next start from judging it again.
	if err := e.saveWarden(ctx, rec, warden.Report{Version: warden.Version, Verdict: warden.Undecided, Model: warden.ModelJudging}); err != nil {
		return err
	}
	rep := warden.Check(in)
	if rep.NeedsReviewer() {
		if rep, err = e.wardenAsk(ctx, in, rep, &rec); err != nil {
			return err
		}
	}
	if err := e.saveWarden(ctx, rec, rep); err != nil {
		return err
	}
	e.Log.Info("warden: judged", "repo", rc.loop.FullName, "number", it.Number, "head", pr.Head.SHA,
		"verdict", string(rep.Verdict), "findings", len(rep.Findings), "model", string(rep.Model), "why", rep.ModelErr)
	return nil
}

// wardenAgain says whether a head's report is worth making again: its
// review did not happen, and now it might.
func (e *Engine) wardenAgain(prev memory.Warden) bool {
	if warden.ModelState(prev.ModelState) == warden.ModelJudging {
		return prev.Calls < wardenCalls
	}
	if e.Reviewer == nil || e.Warden == nil {
		return false
	}
	age := e.now().Sub(prev.CheckedAt)
	switch warden.ModelState(prev.ModelState) {
	case warden.ModelOff:
		return true
	case warden.ModelCapped:
		return age >= wardenCapRetry
	case warden.ModelFailed, warden.ModelAsking:
		return prev.Calls < wardenCalls && age >= wardenRetry
	}
	return false
}

func (e *Engine) saveWarden(ctx context.Context, rec memory.Warden, rep warden.Report) error {
	b, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	rec.Verdict, rec.ModelState, rec.ReportJSON, rec.CheckedAt = string(rep.Verdict), string(rep.Model), string(b), e.now()
	return e.Store.SaveWarden(ctx, rec)
}

// wardenAsk has the reviewer settle what the rules left open, within the
// month's cap. The call is recorded at the most it can cost before it is
// made, so a crash or an unread answer never leaves it uncounted. Whatever
// goes wrong, the report stays undecided.
func (e *Engine) wardenAsk(ctx context.Context, in warden.Input, rep warden.Report, rec *memory.Warden) (warden.Report, error) {
	req, notShown, err := warden.Prompt(in, rep)
	rep.NotShown = notShown
	if err != nil {
		rep.Model, rep.ModelErr = warden.ModelSkipped, err.Error()
		return rep, nil
	}
	if e.Reviewer == nil || e.Warden == nil {
		return rep, nil
	}
	w := *e.Warden
	rep.ModelName = w.Model
	// No text has more tokens than bytes.
	bytes := int64(len(req.System) + len(req.User) + len(req.Schema))
	price := w.Price
	price.Input = max(price.Input, price.CacheWrite)
	most := price.USD(bytes, wardenOutput, 0, 0)
	now := e.now()
	spent, err := e.Store.WardenSpend(ctx, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		return rep, err
	}
	if spent+most > w.MonthlyUSD {
		rep.Model, rep.ModelErr = warden.ModelCapped, "the warden's monthly cap has no room for this review"
		return rep, nil
	}
	before := *rec
	rec.Calls++
	rec.CostUSD += most
	asking := rep
	asking.Model = warden.ModelAsking
	if err := e.saveWarden(ctx, *rec, asking); err != nil {
		*rec = before
		return rep, err
	}
	ans, err := e.Reviewer.Ask(ctx, openai.Request{Model: w.Model, Effort: w.Effort, System: req.System, User: req.User,
		Schema: req.Schema, MaxOutput: wardenOutput})
	var refused *openai.NotSent
	switch {
	case ans.Usage != nil:
		rec.CostUSD = before.CostUSD + w.Price.USD(ans.Usage.Input, ans.Usage.Output, ans.Usage.CacheWrite, ans.Usage.CacheRead)
	case errors.As(err, &refused):
		*rec = before // nothing was used
	}
	if err == nil {
		var judged warden.Report
		if judged, err = warden.Judge(rep, ans.JSON); err == nil {
			return judged, nil
		}
	}
	rep.Model, rep.ModelErr = warden.ModelFailed, err.Error()
	return rep, nil
}

// wardenInput reads the changed kernel files whole at the merge base and
// the head, and the base kernel's key files. A read that fails is an
// error, so nothing is saved; a file that cannot be read at all is named.
func (e *Engine) wardenInput(ctx context.Context, rc *repoCtx, pr github.PR, pin powers.Input, kernel []powers.Change) (warden.Input, error) {
	in := warden.Input{Powers: pin}
	base := ""
	if pr.Base.SHA != "" {
		var err error
		if base, err = rc.api.MergeBase(ctx, pr.Base.SHA, pr.Head.SHA); err != nil {
			return in, err
		}
	}
	size := 0
	for i, c := range kernel {
		f := warden.File{Change: c}
		if size > wardenBytes {
			f.Unread = "the change's kernel files are too large together"
			in.Kernel = append(in.Kernel, f)
			continue
		}
		if base == "" || i >= wardenFiles {
			f.Unread = "the change has too many kernel files"
			if base == "" {
				f.Unread = "GitHub gave no base to compare with"
			}
			in.Kernel = append(in.Kernel, f)
			continue
		}
		from := c.Path
		if c.PreviousPath != "" {
			from = c.PreviousPath
		}
		var baseNote, headNote string
		var err error
		if f.Base, f.BaseMissing, baseNote, err = e.readAt(ctx, rc, from, base, c.Status == "added"); err != nil {
			return in, err
		}
		if f.Head, f.HeadMissing, headNote, err = e.readAt(ctx, rc, c.Path, pr.Head.SHA, c.Status == "removed"); err != nil {
			return in, err
		}
		if f.Unread = headNote; f.Unread == "" {
			f.Unread = baseNote
		}
		size += len(f.Base) + len(f.Head)
		in.Kernel = append(in.Kernel, f)
	}
	if base == "" {
		return in, nil
	}
	for _, p := range warden.ContextPaths {
		b, missing, note, err := e.readAt(ctx, rc, p, base, false)
		if err != nil {
			return in, err
		}
		if !missing && note == "" {
			in.Context = append(in.Context, warden.Doc{Path: p, Content: b})
		}
	}
	return in, nil
}

// wardenAfter records what followed a judged head: whether the checks on
// its merge commit went red, which is when the lane would have reverted it.
func (e *Engine) wardenAfter(ctx context.Context, rc *repoCtx, it memory.Item, judged string, pr github.PR) error {
	after := ""
	switch {
	case !pr.Merged:
		after = afterClosed
	case pr.Head.SHA != judged:
		after = afterUnjudged
	default:
		runs, err := rc.api.CheckRuns(ctx, pr.MergeSHA)
		if err != nil {
			return err
		}
		done, passed := len(runs) > 0, true
		for _, r := range runs {
			switch r.Conclusion {
			case "failure", "timed_out", "startup_failure":
				after = afterRed
			case "success", "neutral", "skipped":
			default: // cancelled, say: it proved nothing
				passed = false
			}
			done = done && r.Status == "completed"
		}
		since := e.now().Sub(pr.MergedAt)
		switch {
		case after != "":
		case done && since >= wardenSettle && passed:
			after = afterGreen
		case done && since >= wardenSettle:
			after = afterUnknown
		case since >= wardenGiveUp:
			after = afterUnknown
		default:
			return nil
		}
	}
	mergeSHA := ""
	if pr.Merged {
		mergeSHA = pr.MergeSHA
	}
	return e.Store.SetWardenAfter(ctx, it.ID, judged, after, mergeSHA)
}
