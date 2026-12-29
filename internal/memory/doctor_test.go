package memory

import (
	"context"
	"testing"
	"time"
)

func TestDoctorKeepsTheLastReportPerRepo(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	repo := seedRepo(t, s)
	if _, ok, err := s.DoctorOf(ctx, repo); ok || err != nil {
		t.Fatalf("empty: %v %v", ok, err)
	}
	for i, report := range []string{`{"rows":[1]}`, `{"rows":[2]}`} {
		if err := s.SaveDoctor(ctx, Doctor{RepoID: repo, ReportJSON: report, CheckedAt: t0.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	d, ok, err := s.DoctorOf(ctx, repo)
	if err != nil || !ok || d.RepoID != repo || d.ReportJSON != `{"rows":[2]}` || !d.CheckedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("%+v %v %v; want the second report", d, ok, err)
	}
	if err := s.SaveDoctor(ctx, Doctor{RepoID: repo + 99, ReportJSON: "{}", CheckedAt: t0}); err == nil {
		t.Error("a report for a repo chuck does not have was saved")
	}
}
