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

	"github.com/showmethebots/chuck/internal/github"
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

// live sets what GitHub lists as demos' open issues: #30 to #33, each
// opened by chuck's App and, but #30, a sub-issue of #30. mod changes one.
func (f *pagesFixture) live(mod func(map[int]*github.Issue)) *fakeIssues {
	f.t.Helper()
	byN := map[int]*github.Issue{}
	for _, n := range []int{30, 31, 32, 33} {
		is := &github.Issue{Number: n, Title: fmt.Sprintf("Issue %d", n), User: github.User{ID: 343315853, Type: "Bot"}}
		if n != 30 {
			is.ParentIssueURL = "https://api.github.com/repos/showmethebots/demos/issues/30"
		}
		byN[n] = is
	}
	if mod != nil {
		mod(byN)
	}
	l := &fakeIssues{}
	for _, n := range []int{33, 32, 31, 30} {
		if is := byN[n]; is != nil {
			l.issues = append(l.issues, *is)
		}
	}
	f.pages.Issues = l
	f.pages.IssueAuthors = []int64{343315853}
	return l
}

// pressApproveAll presses Approve all on #30 and returns the step-up
// cookie and the state and challenge GitHub was sent.
func (f *pagesFixture) pressApproveAll(numbers string) (*http.Cookie, string, string) {
	f.t.Helper()
	rec := f.postForm("/r/showmethebots/demos/i/30/act", f.form("action", "approve_all", "back", "repo", "numbers", numbers))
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
	f.live(nil)

	body := f.get("/r/showmethebots/demos").Body.String()
	for _, want := range []string{"Approaches waiting for you", "Approve all 2", "Approve #33, #31 as you?", `value="approve_all"`,
		`name="numbers" value="33,31"`, "is never built",
		"intake summary:</p>", "<p>The approach"} {
		if !strings.Contains(body, want) {
			t.Errorf("repo page: missing %q", want)
		}
	}
	// The parent is never approved itself, so it is not a row to approve.
	if n := strings.Count(body, "/i/30/act"); n != 1 {
		t.Errorf("repo page has %d forms for #30; want only Approve all", n)
	}
	// Its issues are shown in the approach, not again as rows to approve.
	if strings.Contains(body, "/i/31/act") || strings.Contains(body, "/i/33/act") {
		t.Error("repo page: sub-issues Approve all takes are also rows with buttons")
	}
	item := f.get("/r/showmethebots/demos/i/30").Body.String()
	if !strings.Contains(item, "Close approach") || strings.Contains(item, "Approve criteria") {
		t.Errorf("parent page buttons wrong:\n%s", item)
	}

	sc, state, challenge := f.pressApproveAll("33,31")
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
		closing := c.number == 30 && c.in.Action == loop.ActionCloseApproach
		if c.in.ActorID != humanID || (c.in.Action != loop.ActionApprove && !closing) {
			t.Fatalf("call %+v", c)
		}
		approved = append(approved, c.number)
	}
	// The approach itself is closed last, once its issues are in.
	if !slices.Equal(approved, []int{33, 31, 30}) {
		t.Fatalf("approved %v; want 33, 31, then the approach 30 closed", approved)
	}
}

// A parent with criteria of its own is work too: it goes first.
func TestAnApproachWithItsOwnCriteriaStartsWithTheParent(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.approach(true)
	f.live(nil)
	body := f.get("/r/showmethebots/demos").Body.String()
	if !strings.Contains(body, "Approve all 3") || !strings.Contains(body, "Approve #30, #33, #31 as you?") {
		t.Errorf("repo page: approach with criteria wrong")
	}
	sc, state, challenge := f.pressApproveAll("30,33,31")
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
		name, path, numbers string
		setup               func(*pagesFixture)
	}{
		{"not an approach", "/r/showmethebots/demos/i/31", "31", func(f *pagesFixture) { f.approach(false); f.live(nil) }},
		{"a plain issue", "/r/showmethebots/demos/i/9", "9", func(f *pagesFixture) { f.waiting(); f.live(nil) }},
		{"GitHub not read", "/r/showmethebots/demos/i/30", "33,31", func(f *pagesFixture) {
			f.approach(false)
			f.live(nil).err = fmt.Errorf("down")
		}},
		// An issue that came back to waiting after the page was drawn is
		// never approved by a confirm that did not name it.
		{"the list changed", "/r/showmethebots/demos/i/30", "33", func(f *pagesFixture) { f.approach(false); f.live(nil) }},
		{"nothing waiting", "/r/showmethebots/demos/i/30", "", func(f *pagesFixture) {
			f.approach(false)
			f.live(nil)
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
			rec := f.postForm(c.path+"/act", f.form("action", "approve_all", "numbers", c.numbers))
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != c.path+"?refused=1" {
				t.Fatalf("approve all: %d %q", rec.Code, rec.Header().Get("Location"))
			}
			if cookieNamed(rec, stepUpCookie) != nil || len(act.calls()) != 0 || len(f.labels()) != 0 {
				t.Fatal("a refused approve all started a sign-in, labeled or acted")
			}
		})
	}
}

// What only a person should read first is left out of Approve all and
// listed with why: an issue GitHub no longer lists under the parent, one
// that retires tests, one a stranger opened, one GitHub did not list.
func TestApproveAllLeavesOutWhatIsHeld(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(map[int]*github.Issue)
		why  string
	}{
		{"moved to another parent", func(m map[int]*github.Issue) {
			m[31].ParentIssueURL = "https://api.github.com/repos/showmethebots/demos/issues/300"
		}, "GitHub no longer lists it under #30"},
		{"supersedes a test", func(m map[int]*github.Issue) { m[31].Body = "Supersedes: #3 AC-2" }, "retires tests"},
		{"opened by a stranger", func(m map[int]*github.Issue) { m[31].User = github.User{ID: 999, Type: "User"} }, "outside humans"},
		{"opened by a builder", func(m map[int]*github.Issue) { m[31].User = github.User{ID: 368075152, Type: "Bot"} }, "outside humans"},
		{"not listed", func(m map[int]*github.Issue) { delete(m, 31) }, "not among the open issues"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, act := newActionsFixture(t)
			f.seed()
			f.approach(false)
			f.live(c.mod)
			body := f.get("/r/showmethebots/demos").Body.String()
			if !strings.Contains(body, "Approve all 1") || !strings.Contains(body, `name="numbers" value="33"`) ||
				!strings.Contains(body, "Left out, to approve one by one") || !strings.Contains(body, c.why) {
				t.Fatalf("card does not hold #31 (%s):\n%s", c.why, body)
			}
			// The page's list is the one the press must match.
			sc, state, challenge := f.pressApproveAll("33")
			f.gh.issue("code-h", challenge, humanID)
			if rec := f.callback(state, "code-h", sc, f.cookie); rec.Code != http.StatusSeeOther {
				t.Fatalf("callback: %d", rec.Code)
			}
			var approved []int
			for _, c := range act.calls() {
				approved = append(approved, c.number)
			}
			// #31 still waits, so the approach is not closed.
			if !slices.Equal(approved, []int{33}) {
				t.Fatalf("approved %v; want only 33", approved)
			}
		})
	}
}

// A person in humans may open an issue an approach takes.
func TestApproveAllTakesAPersonsIssue(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(func(m map[int]*github.Issue) { m[31].User = github.User{ID: humanID, Type: "User"} })
	if body := f.get("/r/showmethebots/demos").Body.String(); !strings.Contains(body, "Approve all 2") {
		t.Fatal("a human's issue was held")
	}
}

// Once nothing of an approach waits, the parent still waiting is closed
// with a plain press: nothing goes on GitHub as the person.
func TestCloseApproachIsAPlainPress(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	f.approach(false)
	f.live(nil)
	ctx := context.Background()
	for _, n := range []int{31, 33} {
		it, err := f.store.ItemByNumber(ctx, f.repoID("demos"), memory.KindIssue, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Commit(ctx, f.clock(), memory.Change{ItemID: it.ID, From: "awaiting-approval", To: "ready",
			InputKind: "dashboard", Actor: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	body := f.get("/r/showmethebots/demos").Body.String()
	if !strings.Contains(body, "Close approach") || strings.Contains(body, "Approve all") {
		t.Fatalf("card buttons wrong:\n%s", body)
	}
	rec := f.postForm("/r/showmethebots/demos/i/30/act", f.form("action", "close_approach", "back", "repo"))
	if rec.Code != http.StatusSeeOther || cookieNamed(rec, stepUpCookie) != nil {
		t.Fatalf("close approach: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 30 || calls[0].in.Action != loop.ActionCloseApproach || len(f.labels()) != 0 {
		t.Fatalf("calls %+v, labels %v", calls, f.labels())
	}
}
