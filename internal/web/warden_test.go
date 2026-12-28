package web

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/warden"
)

func TestAPRCardShowsItsWarden(t *testing.T) {
	f, _ := newActionsFixture(t)
	webhookUndo(t, f)
	ctx := context.Background()
	rp, err := f.store.RepoByName(ctx, "showmethebots", "docket")
	if err != nil {
		t.Fatal(err)
	}
	it, err := f.store.ItemByNumber(ctx, rp.ID, memory.KindPR, 76)
	if err != nil {
		t.Fatal(err)
	}
	if body := f.get("/").Body.String(); strings.Contains(body, "Warden") {
		t.Error("a PR the warden never judged shows a warden block")
	}
	b, _ := json.Marshal(warden.Report{Version: 1, Verdict: warden.Refused, Model: warden.ModelDone, ModelName: "gpt-x", Summary: "Drops a check" + hostile,
		Findings: []warden.Finding{
			{Level: warden.Ask, Rule: "a job is gone", What: "test" + hostile, File: ".github/workflows/ci.yml", Line: 7, ID: "q1", Answer: warden.Weakens, Why: "Nothing runs it" + hostile},
			{Level: warden.Ask, Rule: "a trigger changed", File: "a.yml", ID: "q2", Answer: warden.Clear, Why: "Same events"}},
		Problems: []warden.Problem{{File: "AGENTS.md", Kind: warden.Weakens, Why: "A rule is softer"}}})
	if err := f.store.SaveWarden(ctx, memory.Warden{ItemID: it.ID, HeadSHA: "c65967287e986c5ab3e8fa74c56d168fc433c701", BaseRef: "main",
		Version: 1, Verdict: "refuse", ModelState: "done", Calls: 1, CostUSD: 1.25, ReportJSON: string(b), CheckedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/r/showmethebots/docket/i/76"} {
		body := f.get(path).Body.String()
		for _, want := range []string{
			"Warden · shadow, decides nothing · at <span class=\"mono\">c659672</span>",
			`<div class="powers warden refuse">`,
			"Would go back to the builder: a check gets weaker.",
			"Drops a check&lt;script&gt;", "test&lt;script&gt;", "Nothing runs it&lt;script&gt;",
			`<span class="mono">.github/workflows/ci.yml:7</span>`,
			"A rule is softer", "1 checked and cleared</summary>", "Reviewed by gpt-x",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		if strings.Contains(body, "check<script>") || strings.Contains(body, "it<script>") {
			t.Errorf("%s: unescaped", path)
		}
	}
	if body := f.get("/spend").Body.String(); !strings.Contains(body, "Warden (OpenAI)") || !strings.Contains(body, "1.25") {
		t.Error("the spend page leaves the warden out")
	}
}

func TestWardenLines(t *testing.T) {
	for _, c := range []struct {
		r     warden.Report
		after string
		line  string
		note  string
	}{
		{warden.Report{Verdict: warden.Pass, Model: warden.ModelDone}, "green", "Would merge without you: no check gets weaker.", "every check passed"},
		{warden.Report{Verdict: warden.Pass, Model: warden.ModelDone}, "red", "Would merge without you: no check gets weaker.", "would have reverted it"},
		{warden.Report{Verdict: warden.ForPerson, NoCharter: true}, "", "Would ask you one thing: whether it may have a new power.", "no charter yet"},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelOff, NotShown: 2}, "", "Would hold: its reviewer is off, so nothing has cleared this change.", "2 files outside"},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelJudging}, "", "Would hold: chuck stopped while judging it.", ""},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelAsking, More: 1}, "", "Would hold: its reviewer has not answered yet.", "1 more finding not listed"},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelFailed, ModelErr: "OpenAI answered 500"}, "", "Would hold: OpenAI answered 500.", ""},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelSkipped}, "", "Would hold: chuck could not read all of it.", ""},
		{warden.Report{Verdict: warden.Undecided, Model: warden.ModelDone}, "", "Would hold: its reviewer could not tell.", ""},
	} {
		b, _ := json.Marshal(c.r)
		v := wardenViewOf(memory.Warden{HeadSHA: "abcdef0123", ReportJSON: string(b), AfterState: c.after})
		if v == nil || v.Line != c.line || !strings.Contains(strings.Join(v.Notes, "\n"), c.note) {
			t.Errorf("%+v", v)
		}
	}
	if wardenViewOf(memory.Warden{ReportJSON: "{"}) != nil {
		t.Error("an unreadable report was laid out")
	}
	if wardenViewOf(memory.Warden{ReportJSON: `{"verdict":"outside"}`}) != nil {
		t.Error("a PR that no longer changes the kernel shows a warden block")
	}
}
