package web

// A PR's warden report (#200), in shadow: whether a change to the kernel
// weakens a check, and who would settle it. The rules' words are fixed; the
// names are the PR's files' and the reasons are the reviewing model's own,
// which may quote the PR, so both are clipped and rendered as text. It
// decides nothing, and says so.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/warden"
)

// wardenView is the warden block of a PR's card.
type wardenView struct {
	Verdict string // the report's verdict: the block's color
	Line    string
	Head    string // short head sha the report is for
	Summary string // the reviewer's words on the whole change
	Open    []powerRow
	Cleared []powerRow // questions the reviewer cleared
	Notes   []string
}

var answerMarks = map[warden.Answer]string{warden.Clear: "pass", warden.Weakens: "fail", warden.NewPower: "unsure", warden.Unsure: "unsure"}

// wardenViewOf lays out a stored report, or nil when it cannot be read or the
// PR no longer changes the kernel.
func wardenViewOf(rec memory.Warden) *wardenView {
	var r warden.Report
	if json.Unmarshal([]byte(rec.ReportJSON), &r) != nil || r.Verdict == warden.Outside {
		return nil
	}
	v := &wardenView{Verdict: string(r.Verdict), Head: shortSHA(rec.HeadSHA), Summary: clip(proseMax, r.Summary)}
	for _, f := range r.Findings {
		row := powerRow{Label: clip(titleClip, f.Rule), What: clip(titleClip, f.What), Where: clip(titleClip, f.File), Note: clip(proseMax, f.Why)}
		if f.File != "" && f.Line > 0 {
			row.Where += fmt.Sprintf(":%d", f.Line)
		}
		row.Mark = "unsure"
		switch f.Level {
		case warden.Refuse:
			row.Mark = "fail"
		case warden.Ask:
			if m := answerMarks[f.Answer]; m != "" {
				row.Mark = m
			}
		}
		if row.Mark == "pass" {
			v.Cleared = append(v.Cleared, row)
		} else {
			v.Open = append(v.Open, row)
		}
	}
	for _, p := range r.Problems {
		mark := answerMarks[p.Kind]
		if mark == "" || mark == "pass" {
			mark = "unsure"
		}
		v.Open = append(v.Open, powerRow{Mark: mark, Label: "The reviewer found", Where: clip(titleClip, p.File), Note: clip(proseMax, p.Why)})
	}
	switch r.Verdict {
	case warden.Pass:
		v.Line = "Would merge without you: no check gets weaker."
	case warden.Refused:
		v.Line = "Would go back to the builder: a check gets weaker."
	case warden.ForPerson:
		v.Line = "Would ask you one thing: whether it may have a new power."
	default:
		v.Line = "Would hold: " + undecidedWhy(r)
	}
	if r.Model == warden.ModelDone {
		v.Notes = append(v.Notes, "Reviewed by "+clip(titleClip, r.ModelName)+", which sees only the change, the charter and the kernel before it.")
	}
	if r.NoCharter {
		v.Notes = append(v.Notes, "There is no charter yet, so every new power counts as one nobody granted.")
	}
	if r.NotShown > 0 {
		v.Notes = append(v.Notes, plural(r.NotShown, "file")+" outside the kernel did not go to the reviewer.")
	}
	if r.More > 0 {
		v.Notes = append(v.Notes, plural(r.More, "more finding")+" not listed.")
	}
	switch rec.AfterState {
	case "red":
		v.Notes = append(v.Notes, "After it merged, a check failed: the warden would have reverted it.")
	case "green":
		v.Notes = append(v.Notes, "After it merged, every check passed.")
	}
	return v
}

// undecidedWhy says what kept the warden from a verdict.
func undecidedWhy(r warden.Report) string {
	switch r.Model {
	case warden.ModelOff:
		return "its reviewer is off, so nothing has cleared this change."
	case warden.ModelJudging:
		return "chuck stopped while judging it."
	case warden.ModelAsking:
		return "its reviewer has not answered yet."
	case warden.ModelSkipped, warden.ModelCapped, warden.ModelFailed:
		if r.ModelErr != "" {
			return clip(detailClip, r.ModelErr) + "."
		}
		return "chuck could not read all of it."
	}
	return "its reviewer could not tell."
}

// wardenOf is the newest warden report on a PR, laid out; nil before one.
func (p *Pages) wardenOf(ctx context.Context, it memory.Item) (*wardenView, error) {
	rec, ok, err := p.Store.LatestWarden(ctx, it.ID)
	if err != nil || !ok {
		return nil, err
	}
	return wardenViewOf(rec), nil
}
