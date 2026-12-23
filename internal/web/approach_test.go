package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

// approach adds to demos parent #30, which intake split into #33, #31 and
// #32 (in that order) and which has no criteria of its own; #32 is
// already approved. withCriteria gives the parent criteria of its own.
func (f *pagesFixture) approach(withCriteria bool) {
	f.t.Helper()
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	repo := f.repoID("demos")
	issue := func(n, criteria int, state string) memory.Change {
		return memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: n, Title: fmt.Sprintf("Issue %d", n),
			CriteriaCount: criteria}, To: state, InputKind: "verdict", Actor: "chuck"}
	}
	parentCriteria := 0
	if withCriteria {
		parentCriteria = 2
	}
	c, err := f.store.Commit(ctx, at, issue(30, parentCriteria, "awaiting-approval"), issue(31, 3, "awaiting-approval"),
		issue(32, 1, "ready"), issue(33, 2, "awaiting-approval"))
	if err != nil {
		f.t.Fatal(err)
	}
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[0].ItemID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("approach"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal(loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: "The approach", SubIssues: []int{33, 31, 32}})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(b)}, at); err != nil {
		f.t.Fatal(err)
	}
	// chuck took the split.
	if _, err := f.store.Commit(ctx, at, memory.Change{ItemID: c[0].ItemID, From: "awaiting-approval", To: "awaiting-approval",
		InputKind: "verdict", InputRef: fmt.Sprint(run.ID), Actor: "chuck"}); err != nil {
		f.t.Fatal(err)
	}
}

// pressApproveAll presses Approve all on #30 and returns the step-up
// cookie and the state and challenge GitHub was sent.
func (f *pagesFixture) pressApproveAll() (*http.Cookie, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/30/act", f.form("action", "approve_all", "back", "repo"))
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("approve all press: status %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/login/oauth/authorize" {
		f.t.Fatalf("approve all redirect: %s", rec.Header().Get("Location"))
	}
	return cookieNamed(rec, stepUpCookie), loc.Query().Get("state"), loc.Query().Get("code_challenge")
}

func TestAnApproachIsApprovedInOnePress(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.approach(false)

	body := f.get("/r/showmethebots/demos").Body.String()
	for _, want := range []string{"Approaches waiting for you", "Approve all 2", "Approve #33, #31 as you?", `value="approve_all"`,
		"intake summary: The approach"} {
		if !strings.Contains(body, want) {
			t.Errorf("repo page: missing %q", want)
		}
	}
	// The parent is never approved itself, so it is not a row to approve.
	if n := strings.Count(body, "/i/30/act"); n != 1 {
		t.Errorf("repo page has %d forms for #30; want only Approve all", n)
	}
	if !strings.Contains(body, "/i/31/act") || !strings.Contains(body, "/i/33/act") {
		t.Error("repo page: sub-issues lost their own Approve criteria")
	}
	item := f.get("/r/showmethebots/demos/i/30").Body.String()
	if !strings.Contains(item, "Approve all 2") || strings.Contains(item, "Approve criteria") {
		t.Errorf("parent page buttons wrong:\n%s", item)
	}

	sc, state, challenge := f.pressApproveAll()
	if len(act.calls()) != 0 || len(f.labels()) != 0 {
		t.Fatal("the press acted before the sign-in came back")
	}
	f.gh.issue("code-a", challenge, humanID)
	rec := f.callback(state, "code-a", sc, f.cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/r/showmethebots/demos" {
		t.Fatalf("callback: %d %q\n%s", rec.Code, rec.Header().Get("Location"), f.log)
	}
	want := []string{
		"user-code-a /repos/showmethebots/demos/issues/33/labels " + loop.LabelReady,
		"user-code-a /repos/showmethebots/demos/issues/31/labels " + loop.LabelReady,
	}
	if got := f.labels(); !slices.Equal(got, want) {
		t.Fatalf("labels %v; want %v", got, want)
	}
	if got := f.revoked(); !slices.Equal(got, []string{"user-code-a"}) {
		t.Fatalf("revoked %v", got)
	}
	var approved []int
	for _, c := range act.calls() {
		if c.in.Action != loop.ActionApprove || c.in.ActorID != humanID {
			t.Fatalf("call %+v", c)
		}
		approved = append(approved, c.number)
	}
	if !slices.Equal(approved, []int{33, 31}) {
		t.Fatalf("approved %v; want 33 then 31", approved)
	}
}

// A parent with criteria of its own is work too: it goes first.
func TestAnApproachWithItsOwnCriteriaStartsWithTheParent(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.approach(true)
	body := f.get("/r/showmethebots/demos").Body.String()
	if !strings.Contains(body, "Approve all 3") || !strings.Contains(body, "Approve #30, #33, #31 as you?") {
		t.Errorf("repo page: approach with criteria wrong")
	}
	sc, state, challenge := f.pressApproveAll()
	f.gh.issue("code-b", challenge, humanID)
	if rec := f.callback(state, "code-b", sc, f.cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("callback: %d", rec.Code)
	}
	var approved []int
	for _, c := range act.calls() {
		approved = append(approved, c.number)
	}
	if !slices.Equal(approved, []int{30, 33, 31}) {
		t.Fatalf("approved %v; want 30, 33, 31", approved)
	}
}

func TestApproveAllRefusals(t *testing.T) {
	for _, c := range []struct {
		name, path string
		setup      func(*pagesFixture)
	}{
		{"not an approach", "/r/showmethebots/demos/i/31", func(f *pagesFixture) { f.approach(false) }},
		{"a plain issue", "/r/showmethebots/demos/i/9", func(f *pagesFixture) { f.waiting() }},
		{"nothing waiting", "/r/showmethebots/demos/i/30", func(f *pagesFixture) {
			f.approach(false)
			ctx := context.Background()
			for _, n := range []int{31, 33} {
				it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, n)
				if err != nil {
					f.t.Fatal(err)
				}
				if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-approval", To: "ready",
					InputKind: "dashboard", Actor: "x"}); err != nil {
					f.t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, act := newActionsFixture(t)
			f.seed()
			c.setup(f)
			rec := f.postForm(c.path+"/act", f.form("action", "approve_all"))
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != c.path+"?refused=1" {
				t.Fatalf("approve all: %d %q", rec.Code, rec.Header().Get("Location"))
			}
			if cookieNamed(rec, stepUpCookie) != nil || len(act.calls()) != 0 || len(f.labels()) != 0 {
				t.Fatal("a refused approve all started a sign-in, labeled or acted")
			}
		})
	}
}
