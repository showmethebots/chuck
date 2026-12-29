package web

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// doctorView is what chuck's server last found when it ran doctor on a repo
// before assigning work there (#168). It is chuck's own reading, with its
// App's token: the fuller table of a person's sign-in is on /repos.
type doctorView struct {
	// Blocking are the misses, which hold every assignment. Review and
	// NotChecked hold nothing.
	Blocking, Review, NotChecked []doctor.Row
	// Passed counts the rest, and Waiting the approved issues in ready.
	Passed, Waiting int
	CheckedAt       time.Time
}

// doctorOf is nil where chuck assigns nothing whatever doctor says: a repo
// not in the loop, one that names no builder, or one it has not run on yet.
func (p *Pages) doctorOf(ctx context.Context, rp memory.Repo, items []memory.Item) (*doctorView, error) {
	if !rp.Enabled {
		return nil, nil
	}
	cfg, err := config.ParseLoop([]byte(rp.ConfigJSON))
	if err != nil || len(cfg.Builders) == 0 {
		return nil, nil
	}
	d, ok, err := p.Store.DoctorOf(ctx, rp.ID)
	if err != nil || !ok {
		return nil, err
	}
	var rep doctor.Report
	if err := json.Unmarshal([]byte(d.ReportJSON), &rep); err != nil {
		return nil, err
	}
	v := &doctorView{CheckedAt: d.CheckedAt}
	for _, r := range rep.Rows {
		switch r.Status {
		case doctor.Pass:
			v.Passed++
		case doctor.Review:
			v.Review = append(v.Review, r)
		case doctor.NotChecked:
			v.NotChecked = append(v.NotChecked, r)
		default:
			v.Blocking = append(v.Blocking, r)
		}
	}
	for _, it := range items {
		if loop.State(it.State) == loop.StateReady {
			v.Waiting++
		}
	}
	return v, nil
}

// doctorHolds says whether doctor is what keeps a repo's ready issues from
// a builder. Only a repo with one waiting is looked up.
func (p *Pages) doctorHolds(ctx context.Context, rp memory.Repo, items []memory.Item) (bool, error) {
	if !slices.ContainsFunc(items, func(it memory.Item) bool { return loop.State(it.State) == loop.StateReady }) {
		return false, nil
	}
	v, err := p.doctorOf(ctx, rp, items)
	return v != nil && len(v.Blocking) > 0, err
}
