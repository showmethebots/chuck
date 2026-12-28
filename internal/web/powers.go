package web

// A PR's powers check (#196), in shadow: what the change can newly do and
// whether the repo's charter grants it. Every word here is fixed text but
// the findings' names and paths, which come from the PR's files and are
// clipped and rendered as text. It decides nothing, and says so.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/powers"
)

// powersView is the powers block of a PR's card.
type powersView struct {
	Verdict string // the report's verdict: the block's color
	Line    string
	Head    string // short head sha the report is for
	Open    []powerRow
	Kernel  []powerRow
	Inside  []powerRow
	Notes   []string
}

// powerRow is one finding.
type powerRow struct {
	Mark  string // fail, unsure or pass
	Label string // the kind in words
	What  string
	Where string // file:line, or ""
	Note  string
}

var kindWords = map[powers.Kind]string{
	powers.KindDestructive:   "Loses or writes data",
	powers.KindSend:          "Sends or charges",
	powers.KindHost:          "New outbound host",
	powers.KindFrame:         "New host in the CSP",
	powers.KindEnv:           "New secret or binding",
	powers.KindScope:         "New scope or permission",
	powers.KindDependency:    "New dependency",
	powers.KindInstallScript: "Install script",
	powers.KindPackageRule:   "Package script or override",
	powers.KindTrigger:       "New cron or route",
	powers.KindUnread:        "Could not read",
	powers.KindKernel:        "Kernel file",
}

// powersViewOf lays out a stored report, or nil when it cannot be read.
func powersViewOf(p memory.Powers) *powersView {
	var r powers.Report
	if json.Unmarshal([]byte(p.ReportJSON), &r) != nil {
		return nil
	}
	v := &powersView{Verdict: string(r.Verdict), Head: shortSHA(p.HeadSHA)}
	deps := false
	for _, f := range r.Findings {
		row := powerRow{Label: kindWords[f.Kind], What: clip(titleClip, f.What), Note: clip(titleClip, f.Note)}
		if row.Label == "" {
			row.Label = "Other"
		}
		if f.File != "" && f.File != f.What {
			row.Where = clip(titleClip, f.File)
			if f.Line > 0 {
				row.Where += fmt.Sprintf(":%d", f.Line)
			}
		}
		switch {
		case f.Inside:
			row.Mark = "pass"
			v.Inside = append(v.Inside, row)
		case f.Kind == powers.KindKernel:
			row.Mark = "unsure"
			v.Kernel = append(v.Kernel, row)
		default:
			row.Mark = "fail"
			v.Open = append(v.Open, row)
		}
		if f.Kind == powers.KindDependency {
			deps = true
		}
	}
	n := len(v.Open) + r.MoreOutside
	switch r.Verdict {
	case powers.VerdictInside:
		v.Line = "Inside the charter: it adds no new power."
		if len(v.Inside) > 0 {
			v.Line = "Inside the charter: every power it adds is granted."
		}
	case powers.VerdictOutside:
		v.Line = fmt.Sprintf("Outside the charter: %s would need your yes.", plural(n, "new power"))
	case powers.VerdictKernel:
		v.Line = "Kernel edit only: it changes files the charter keeps for you. That is a builder habit, not a new power."
	case powers.VerdictNoCharter:
		v.Line = "No charter yet, so nothing is inside one."
		if n > 0 {
			v.Line = fmt.Sprintf("No charter yet. With one, %s would need your yes.", plural(n, "new power"))
		} else if len(v.Kernel) == 0 {
			v.Line = "No charter yet. It adds no new power."
		}
	case powers.VerdictBadCharter:
		v.Line = "The charter on the default branch could not be read: " + clip(detailClip, r.CharterErr)
	default:
		v.Line = "The powers check said something chuck does not know how to show."
	}
	if r.Verdict == powers.VerdictOutside && len(v.Kernel) > 0 {
		v.Notes = append(v.Notes, "It also edits kernel files.")
	}
	if r.More > 0 {
		note := "1 more finding is not listed."
		if r.More > 1 {
			note = fmt.Sprintf("%d more findings are not listed.", r.More)
		}
		v.Notes = append(v.Notes, note)
	}
	if r.MinAgeDays > 0 && deps {
		v.Notes = append(v.Notes, fmt.Sprintf("The charter wants new packages at least %d days old. chuck does not check that yet.", r.MinAgeDays))
	}
	return v
}

// powersOf is the newest powers report on a PR, laid out; nil before one.
func (p *Pages) powersOf(ctx context.Context, it memory.Item) (*powersView, error) {
	rec, ok, err := p.Store.LatestPowers(ctx, it.ID)
	if err != nil || !ok {
		return nil, err
	}
	return powersViewOf(rec), nil
}
