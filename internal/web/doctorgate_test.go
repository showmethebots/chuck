package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/memory"
)

const staffedLoop = `{"default_branch":"main","wip_limit":1,"merge_method":"SQUASH","builders":["tinker"],
 "limits":{"review_rounds":3,"stale_hours":6},"models":{"default":"claude-sonnet-5-5"},"max_turns":{"default":10},
 "machines":{"default":"shared-cpu-1x:1024"}}`

// doctored seeds the pages with a loop.json that names a builder and a
// report of rows.
func (f *pagesFixture) doctored(loopJSON string, rows ...doctor.Row) {
	f.t.Helper()
	ctx := context.Background()
	rp, err := f.store.RepoByName(ctx, "showmethebots", "demos")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.SetRepoConfig(ctx, rp.ID, loopJSON, "0123456789abcdef", f.clock()); err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal(doctor.Report{Repo: "showmethebots/demos", Rows: rows})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.SaveDoctor(ctx, memory.Doctor{RepoID: rp.ID, ReportJSON: string(b), CheckedAt: f.clock()}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pagesFixture) repoPage() string {
	f.t.Helper()
	const path = "/r/showmethebots/demos"
	rec := f.get(path)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	checkPageHeaders(f.t, path, rec)
	return rec.Body.String()
}

var (
	passRow   = doctor.Row{Check: "rulesets", Status: doctor.Pass, Detail: "3 active"}
	missRow   = doctor.Row{Check: "CODEOWNERS owner", Status: doctor.Miss, Detail: "not one owner " + hostile, Fixer: doctor.FixWriter}
	unreadRow = doctor.Row{Check: "tag lock", Status: doctor.Miss, Detail: "could not read the rulesets (HTTP 502)", Fixer: doctor.FixAdmin}
	reviewRow = doctor.Row{Check: "required checks", Status: doctor.Review, Detail: "ci.yml job extra: a person decides", Fixer: doctor.FixAdmin}
	secretRow = doctor.Row{Check: "secrets", Status: doctor.NotChecked, Detail: "chuck's App has no permission to read the repository secrets", Fixer: doctor.FixAdmin}
)

const blocked = "Doctor is blocking assignment"

// #168, AC-2 and AC-6: each check that misses, with its detail and who can
// fix it, on the repo's page.
func TestRepoPageNamesWhatDoctorBlocksOn(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	f.doctored(staffedLoop, passRow, missRow, unreadRow, reviewRow, secretRow)
	_, body, ok := strings.Cut(f.repoPage(), blocked)
	if !ok {
		t.Fatal("the page does not say doctor is blocking assignment")
	}
	card, rest, _ := strings.Cut(body, "</section>")
	for _, want := range []string{"these 2 checks pass", "1 approved issue waits", "CODEOWNERS owner", "not one owner &lt;script&gt;", doctor.FixWriter,
		"tag lock", "could not read the rulesets (HTTP 502)", doctor.FixAdmin} {
		if !strings.Contains(card, want) {
			t.Errorf("the block lacks %q", want)
		}
	}
	for _, gone := range []string{"required checks", "secrets"} {
		if strings.Contains(card, gone) {
			t.Errorf("the block lists %q, which holds nothing", gone)
		}
	}
	if !strings.Contains(rest, "1 passed, 2 blocking, 1 to look at, 1 not checked by the server") {
		t.Error("no summary of every row")
	}
	if home := f.get("/?tab=moving").Body.String(); !strings.Contains(home, `<a href="/r/showmethebots/demos">held by doctor</a>`) {
		t.Error("Home does not say the ready issue is held by doctor")
	}
}

// AC-4 and AC-5: rows that hold nothing are listed and nothing is blocked.
func TestRepoPageListsWhatDoctorDoesNotBlockOn(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	f.doctored(staffedLoop, passRow, reviewRow, secretRow)
	body := f.repoPage()
	if strings.Contains(body, blocked) {
		t.Error("the page says doctor blocks with no miss")
	}
	_, look, ok := strings.Cut(body, "To look at")
	look, unchecked, ok2 := strings.Cut(look, "Not checked by the server")
	if !ok || !ok2 {
		t.Fatal("no lists of the rows to look at and not checked")
	}
	if !strings.Contains(look, "ci.yml job extra: a person decides") || strings.Contains(look, "repository secrets") {
		t.Errorf("rows to look at: %s", look)
	}
	if !strings.Contains(unchecked, "repository secrets") {
		t.Error("secrets is not under not checked by the server")
	}
	if strings.Contains(f.get("/?tab=moving").Body.String(), "held by doctor") {
		t.Error("Home says doctor holds an issue with no miss")
	}
}

// Where chuck has not run doctor, or would assign nothing, the page says
// nothing of it: a leftover report is not the repo's state.
func TestRepoPageWithoutDoctor(t *testing.T) {
	f := newPagesFixture(t)
	f.seed()
	if strings.Contains(f.repoPage(), "Doctor") {
		t.Error("a doctor section with no report")
	}
	f.doctored(strings.Replace(staffedLoop, `"builders":["tinker"],`, "", 1), missRow)
	if strings.Contains(f.repoPage(), "Doctor") {
		t.Error("a doctor section on a repo that names no builder")
	}
	if strings.Contains(f.get("/?tab=moving").Body.String(), "held by doctor") {
		t.Error("Home says doctor holds an issue in a repo that names no builder")
	}
}
