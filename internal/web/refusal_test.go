package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/memory"
)

var refusalToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

// refusedTo reports whether loc goes back to back with a refusal notice.
func refusedTo(loc, back string) bool {
	tok, ok := strings.CutPrefix(loc, back+"?refused=")
	return ok && refusalToken.MatchString(tok)
}

// sameLoc is loc == want, where a want ending "?refused=1" stands for any
// refusal notice on that page.
func sameLoc(loc, want string) bool {
	if back, ok := strings.CutSuffix(want, "?refused=1"); ok {
		return refusedTo(loc, back)
	}
	return loc == want
}

func TestExplainSaysWhyAndWhatToDo(t *testing.T) {
	rp := memory.Repo{Owner: "showmethebots", Name: "docket", Enabled: true}
	it := memory.Item{ID: 9, Kind: memory.KindPR, Number: 76, State: "needs-human"}
	items := []memory.Item{
		{ID: 1, Kind: memory.KindIssue, Number: 34, State: "building"},
		{ID: 2, Kind: memory.KindPR, Number: 78, State: "review"},
		{ID: 4, Kind: memory.KindPR, Number: 80, State: "validating"},
		{ID: 3, Kind: memory.KindIssue, Number: 12, State: "ready"},
		it,
	}
	for _, c := range []struct {
		reason   string
		why, do  string
		withItem bool
	}{
		{"WIP limit 1 reached", "showmethebots/docket builds and reviews 1 item at a time, and 2 are in progress: #34 building, #78 review.", "Press it again once 2 of them finish.", true},
		{"WIP limit 2 reached", "builds and reviews 2 items at a time, and 2 are in progress", "Press it again once one of them finishes.", true},
		{"waiting for #80 to finish on dev", "#80 is on dev now, and merged PRs take turns there", "Press it again once #80 finishes on dev.", false},
		{"WIP limit 3 reached", "builds and reviews 3 items at a time, and that many are in progress.", "once a slot frees", false},
		{"run 8 is still open; cancel it before re-queueing", "run 8 is still open", "Cancel that run", false},
		{"run 6 is not the open run 7", "showed run 6, but run 7", "", false},
		{"item is validating, not needs-human", "moved on to validating", "press again only if", false},
		{"PR already merged (validating)", "moved on to merged", "", false},
		{"requeue by a non-human", "humans", "add your GitHub login", false},
		{"waiting for a signed push and a free review slot", "tie to its builder", "Nothing to press", false},
		{"nothing to re-queue to", "no step to send this item back to", "Close it out", false},
		{"cannot re-queue: PR no longer open on the reviewed head and base", "head or base moved", "marks it ready again", false},
		{"no builder to send it back to", "no builder", "", false},
		{"something new", "chuck refused it (something new).", "where it stands", false},
	} {
		var held []memory.Item
		var self *memory.Item
		if c.withItem {
			held, self = items, &it
		}
		got := explain(c.reason, rp, self, held)
		if !strings.HasPrefix(got.Why, "Nothing changed: ") || !strings.Contains(got.Why, c.why) || !strings.Contains(got.Do, c.do) || got.Do == "" {
			t.Errorf("%q: %+v", c.reason, got)
		}
	}
}

// A refused press reloads the page with the loop's reason, worked into a
// sentence, and with what holds the slots at a WIP limit.
func TestARefusedPressSaysWhy(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	act.refuse, act.reason = true, "WIP limit 1 reached"
	rec := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "requeue"))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !refusedTo(loc, "/r/showmethebots/demos/i/7") {
		t.Fatalf("refused press: %d %q", rec.Code, loc)
	}
	body := f.get(loc).Body.String()
	want := "Nothing changed: showmethebots/demos builds and reviews 1 item at a time, and 1 is in progress: #6 review. Press it again once one of them finishes."
	if !strings.Contains(body, want) {
		t.Fatalf("notice:\n%s", body)
	}
	// Reloading shows it again; a page without the token shows none.
	if !strings.Contains(f.get(loc).Body.String(), want) {
		t.Error("a reload lost the reason")
	}
	if strings.Contains(f.get("/r/showmethebots/demos/i/7").Body.String(), `class="notice"`) {
		t.Error("notice without a refused press")
	}
}

// The URL carries a token, never words: a made-up token, one for another
// person and an expired one show only the plain notice.
func TestARefusalNoticeIsThePressersOwn(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	secret := refusal{Why: "Nothing changed: a reason for someone else.", Do: "Do something."}
	f.pages.refusalsMu.Lock()
	f.pages.refusals = map[string]heldRefusal{
		strings.Repeat("a", 32): {login: "someone-else", note: secret, at: f.clock()},
		strings.Repeat("b", 32): {login: "cwinters8", note: secret, at: f.clock().Add(-refusalTTL - time.Minute)},
	}
	f.pages.refusalsMu.Unlock()
	for _, tok := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32), "Sign+in+at+evil.example", "1"} {
		body := f.get("/r/showmethebots/demos/i/7?refused=" + tok).Body.String()
		if strings.Contains(body, "someone else") || strings.Contains(body, "evil.example") || !strings.Contains(body, plainRefusal.Why) {
			t.Errorf("token %q:\n%s", tok, body)
		}
	}
}

// The notices held are capped, oldest out first.
func TestRefusalsAreCapped(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	act.refuse = true
	var first string
	for i := 0; i <= refusalKeep; i++ {
		loc := f.postForm("/r/showmethebots/demos/i/7/act", f.form("action", "requeue")).Header().Get("Location")
		if i == 0 {
			first = loc
		}
	}
	f.pages.refusalsMu.Lock()
	n := len(f.pages.refusals)
	f.pages.refusalsMu.Unlock()
	if n != refusalKeep {
		t.Errorf("%d notices held, want %d", n, refusalKeep)
	}
	if b := f.get(first).Body.String(); !strings.Contains(b, plainRefusal.Why) {
		t.Error("the oldest notice was kept")
	}
}
