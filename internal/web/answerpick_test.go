package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

func TestChoicesOfAQuestion(t *testing.T) {
	for _, c := range []struct {
		q    string
		want []askChoice
	}{
		{"Which? Options: (a) one; (b) two. Recommended: (b), so it lasts.",
			[]askChoice{{Value: "a", Key: "a", Text: "one"}, {Value: "b", Key: "b", Text: "two.", Rec: true}}},
		{"Which? Options: (a) one; (b) two. Recommended: neither, ask Sam.",
			[]askChoice{{Value: "a", Key: "a", Text: "one"}, {Value: "b", Key: "b", Text: "two."}, {Value: "rec", Text: "neither, ask Sam.", Rec: true}}},
		{"Should it close after the fix, or wait? Recommended: close it.",
			[]askChoice{{Value: "rec", Text: "close it.", Rec: true}}},
		{"Should it block on reviews?",
			[]askChoice{{Value: "yes", Text: "Yes"}, {Value: "no", Text: "No"}}},
		{"Should it block on reviews or misses?", nil},
		{"Which page shows it?", nil},
	} {
		if got := parseAsk(c.q).Choices(); !slices.Equal(got, c.want) {
			t.Errorf("%q:\n got %+v\nwant %+v", c.q, got, c.want)
		}
	}
}

func TestComposeAnswer(t *testing.T) {
	asks, _ := intakeAsks(loop.IntakeVerdict{Outcome: "needs_clarification", Questions: []string{
		"How should it handle checks? Options: (a) block on what it reads; (b) ask a person. Recommended: (a).",
		"Should it close after the fix? Recommended: close it and open a new issue.",
		"Should a review row block?",
		"Which page?",
	}})
	form := url.Values{"pick-0": {"b"}, "pick-1": {"rec"}, "pick-2": {"no"}, "other-3": {" The repo page.\r\nNot the inbox. "},
		"note": {"Thanks."}}
	got, err := composeAnswer(asks, form)
	want := "Q1: How should it handle checks?\nA: (b) ask a person.\n\n" +
		"Q2: Should it close after the fix?\nA: Your recommendation: close it and open a new issue.\n\n" +
		"Q3: Should a review row block?\nA: No.\n\n" +
		"Q4: Which page?\nA: The repo page.\nNot the inbox.\n\nAlso: Thanks."
	if err != nil || got != want {
		t.Fatalf("got %q, %v\nwant %q", got, err, want)
	}
	// Without the script, typed words win over the choice picked (chuck.js
	// empties the box when another choice is tapped); a question with
	// neither is skipped.
	got, err = composeAnswer(asks, url.Values{"pick-0": {"a"}, "other-0": {"Ask Sam."}, "pick-1": {"other"}})
	if err != nil || !strings.Contains(got, "Q1: How should it handle checks?\nA: Ask Sam.") ||
		!strings.Contains(got, "Q2: Should it close after the fix?\nA: (skipped)") || strings.Contains(got, "Also:") {
		t.Fatalf("got %q, %v", got, err)
	}
	for name, f := range map[string]url.Values{
		"nothing answered":       {"pick-1": {"other"}, "note": {"  "}},
		"a choice not offered":   {"pick-0": {"c"}},
		"rec where none is":      {"pick-2": {"rec"}},
		"yes where none is":      {"pick-0": {"yes"}},
		"a long own answer":      {"other-0": {strings.Repeat("é", maxAnswer+1)}},
		"a long note":            {"pick-0": {"a"}, "note": {strings.Repeat("x", maxAnswer+1)}},
		"words that are not UTF": {"other-0": {"\xff"}},
	} {
		if _, err := composeAnswer(asks, f); err == nil {
			t.Errorf("%s: composed", name)
		}
	}
}

// intakeAsked puts issue n in needs-human from intake with the questions
// qs, as intake's verdict, and returns the form's fingerprint for them.
func (f *pagesFixture) intakeAsked(n int, qs ...string) string {
	f.t.Helper()
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	c, err := f.store.Commit(ctx, at, memory.Change{New: &memory.Item{RepoID: f.repoID("demos"), Kind: memory.KindIssue, Number: n, Title: "Doctor"},
		To: "needs-human", EscalatedFrom: "intake", Reason: clarifyPrefix + strings.Join(qs, "; "), InputKind: "verdict", Actor: "chuck"})
	if err != nil {
		f.t.Fatal(err)
	}
	f.intakeVerdict(c[0].ItemID, at, qs...)
	_, fp := intakeAsks(loop.IntakeVerdict{Outcome: "needs_clarification", Questions: qs})
	return fp
}

// intakeVerdict records an intake run on item id that asked qs.
func (f *pagesFixture) intakeVerdict(id int64, at time.Time, qs ...string) {
	f.t.Helper()
	ctx := context.Background()
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: id, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("t" + qs[0]), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		f.t.Fatal(err)
	}
	v, err := json.Marshal(loop.IntakeVerdict{Outcome: "needs_clarification", Summary: "s", Questions: qs})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(v)}, at); err != nil {
		f.t.Fatal(err)
	}
}

var pickQuestions = []string{
	"How should it handle " + hostile + "? Options: (a) block on what it reads; (b) ask a person. Recommended: (a).",
	"Should it close after the fix, or wait? Recommended: close it.",
	"Should a review row block?",
	"Which page should show it?",
}

func TestQuestionsAreChoicesToTap(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	fp := f.intakeAsked(40, pickQuestions...)
	body := f.needsYou()
	for _, want := range []string{
		`action="/r/showmethebots/demos/i/40/answer"`, `name="asked" value="` + fp + `"`,
		`<div role="radiogroup" aria-labelledby="q-`, `<p class="q-text" id="q-`, `-40-0">How should it handle &lt;script&gt;alert(1)&lt;/script&gt;?</p>`,
		`<input type="radio" name="pick-0" value="a" checked><span class="opt-key">a</span><span>block on what it reads <span class="rec-label">Recommended</span></span>`,
		`<input type="radio" name="pick-0" value="b"><span class="opt-key">b</span><span>ask a person.</span>`,
		`<input type="radio" name="pick-1" value="rec" checked><span>close it. <span class="rec-label">Recommended</span></span>`,
		`<input type="radio" name="pick-2" value="yes"><span>Yes</span>`, `<input type="radio" name="pick-2" value="no"><span>No</span>`,
		`<input type="radio" name="pick-2" value="other"><span>Something else</span>`, `name="other-2"`, `data-other="pick-2"`,
		// An open-ended question is a box to type in, nothing to pick.
		`<textarea class="other-text open" name="other-3" rows="2" maxlength="2000" placeholder="Type your answer" aria-label="Your answer"></textarea>`,
		`name="note"`, "Send my answers", "chuck reads the issue again.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("inbox: missing %s", want)
		}
	}
	// The form replaces the typed box and the read-only questions.
	if strings.Contains(body, "Answer something else") || strings.Contains(body, `<ul class="opts">`) {
		t.Error("the card still shows the typed box or the questions to read")
	}
	if strings.Contains(body, `name="pick-3"`) {
		t.Error("an open-ended question offers choices")
	}
	if c := regexp.MustCompile(`name="pick-\d" value="\w+" checked`).FindAllString(body, -1); len(c) != 2 {
		t.Errorf("picked already: %q", c)
	}

	rec := f.postForm("/r/showmethebots/demos/i/40/answer", f.form("back", "home", "asked", fp, "pick-0", "b", "pick-1", "rec", "pick-2", "yes",
		"other-3", "The repo page.", "answer", "ignored when the form names its questions"))
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/login/oauth/authorize" {
		t.Fatalf("press: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	sc, state := cookieNamed(rec, stepUpCookie), loc.Query().Get("state")
	f.gh.mu.Lock()
	f.gh.bodies = map[string]string{"/repos/showmethebots/demos/issues/40": "The ask."}
	f.gh.mu.Unlock()
	f.gh.issue("code-pick", loc.Query().Get("code_challenge"), humanID)
	if rec := f.callback(state, "code-pick", sc, f.cookie); rec.Header().Get("Location") != "/" {
		t.Fatalf("callback: %q\n%s", rec.Header().Get("Location"), f.log)
	}
	f.gh.mu.Lock()
	got := f.gh.bodies["/repos/showmethebots/demos/issues/40"]
	f.gh.mu.Unlock()
	want := "The ask.\n\n## Answer from ucode-1 (chuck dashboard)\n\n" +
		"Q1: How should it handle <script>alert(1)</script>?\nA: (b) ask a person.\n\n" +
		"Q2: Should it close after the fix, or wait?\nA: Your recommendation: close it.\n\n" +
		"Q3: Should a review row block?\nA: Yes.\n\n" +
		"Q4: Which page should show it?\nA: The repo page.\n"
	if got != want {
		t.Fatalf("body %q\nwant %q", got, want)
	}
	calls := act.calls()
	if len(calls) != 1 || calls[0].number != 40 || calls[0].in.Action != loop.ActionRequeue {
		t.Fatalf("calls %+v", calls)
	}
	if strings.Contains(f.log.String(), "ask a person") {
		t.Error("the answer's text reached the log")
	}
}

func TestAnAnswerToQuestionsThatChangedIsNotMade(t *testing.T) {
	f, act := newActionsFixture(t)
	f.seed()
	fp := f.intakeAsked(40, pickQuestions...)
	press := func() *http.Response {
		return f.postForm("/r/showmethebots/demos/i/40/answer", f.form("back", "home", "asked", fp, "pick-0", "a")).Result()
	}
	// A form whose fingerprint is not the questions' is refused before
	// any sign-in, and says so.
	rec := f.postForm("/r/showmethebots/demos/i/40/answer", f.form("back", "home", "asked", "0123", "pick-0", "a"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?answer=changed" {
		t.Fatalf("stale form: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(f.get("/?answer=changed").Body.String(), "questions changed while you answered") {
		t.Error("no notice after a stale form")
	}
	// A choice the question does not offer is refused.
	if rec := f.postForm("/r/showmethebots/demos/i/40/answer", f.form("back", "home", "asked", fp, "pick-0", "c")); rec.Code != http.StatusBadRequest {
		t.Fatalf("a choice not offered: %d", rec.Code)
	}
	// Questions that change during the sign-in leave the issue alone.
	res := press()
	loc, _ := url.Parse(res.Header.Get("Location"))
	var sc *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == stepUpCookie {
			sc = c
		}
	}
	if sc == nil {
		t.Fatalf("no sign-in: %q", res.Header.Get("Location"))
	}
	it, err := f.store.ItemByNumber(context.Background(), f.repoID("demos"), memory.KindIssue, 40)
	if err != nil {
		t.Fatal(err)
	}
	f.intakeVerdict(it.ID, f.clock(), "Which page now?")
	f.gh.issue("code-late", loc.Query().Get("code_challenge"), humanID)
	if rec := f.callback(loc.Query().Get("state"), "code-late", sc, f.cookie); rec.Header().Get("Location") != "/?answer=moved" {
		t.Fatalf("callback: %q\n%s", rec.Header().Get("Location"), f.log)
	}
	if len(f.edits()) != 0 || len(act.calls()) != 0 {
		t.Fatal("an answer was made to questions that changed")
	}
}
