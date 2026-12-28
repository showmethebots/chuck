package web

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/powers"
)

func savePowers(t *testing.T, f *pagesFixture, number int, r powers.Report) {
	t.Helper()
	ctx := context.Background()
	rp, err := f.store.RepoByName(ctx, "showmethebots", "docket")
	if err != nil {
		t.Fatal(err)
	}
	it, err := f.store.ItemByNumber(ctx, rp.ID, memory.KindPR, number)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	if err := f.store.SavePowers(ctx, memory.Powers{ItemID: it.ID, HeadSHA: "c65967287e986c5ab3e8fa74c56d168fc433c701",
		CharterSHA: "c1", Scanner: 1, Verdict: string(r.Verdict), ReportJSON: string(b), CheckedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
}

func TestAPRCardShowsItsPowers(t *testing.T) {
	f, _ := newActionsFixture(t)
	webhookUndo(t, f)
	savePowers(t, f, 76, powers.Report{Version: 1, Verdict: powers.VerdictOutside, MinAgeDays: 14, Findings: []powers.Finding{
		{Kind: powers.KindHost, What: "evil.io" + hostile, File: "src/send.ts", Line: 12},
		{Kind: powers.KindDependency, What: "left-pad", File: "package.json", Note: "runtime dependency"},
		{Kind: powers.KindHost, What: "web.push.apple.com", File: "src/push.ts", Line: 3, Inside: true},
		{Kind: powers.KindKernel, What: ".claude/project-profile.md", File: ".claude/project-profile.md", Note: "changed"},
	}})
	for _, path := range []string{"/", "/r/showmethebots/docket/i/76"} {
		body := f.get(path).Body.String()
		for _, want := range []string{
			"Powers check · shadow, decides nothing · at <span class=\"mono\">c659672</span>",
			`<div class="powers outside">`,
			"Outside the charter: 2 new powers would need your yes.",
			`<span class="mark">New outbound host</span> <span class="mono">evil.io&lt;script&gt;`,
			`<span class="mono">src/send.ts:12</span>`,
			"runtime dependency",
			"1 kernel file</summary>", "1 inside the charter</summary>",
			"It also edits kernel files.",
			"The charter wants new packages at least 14 days old. chuck does not check that yet.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		if strings.Contains(body, "evil.io<script>") {
			t.Errorf("%s: unescaped", path)
		}
	}
}

func TestPowersLines(t *testing.T) {
	view := func(r powers.Report) *powersView {
		b, _ := json.Marshal(r)
		return powersViewOf(memory.Powers{HeadSHA: "abcdef0123", ReportJSON: string(b)})
	}
	kernel := powers.Finding{Kind: powers.KindKernel, What: "AGENTS.md", File: "AGENTS.md"}
	host := powers.Finding{Kind: powers.KindHost, What: "a.io", File: "x.ts", Line: 2}
	for _, c := range []struct {
		r    powers.Report
		want string
	}{
		{powers.Report{Verdict: powers.VerdictInside}, "Inside the charter: it adds no new power."},
		{powers.Report{Verdict: powers.VerdictInside, Findings: []powers.Finding{{Kind: powers.KindHost, What: "a.io", Inside: true}}}, "Inside the charter: every power it adds is granted."},
		{powers.Report{Verdict: powers.VerdictKernel, Findings: []powers.Finding{kernel}}, "Kernel edit only: it changes files the charter keeps for you. That is a builder habit, not a new power."},
		{powers.Report{Verdict: powers.VerdictNoCharter, Findings: []powers.Finding{host}}, "No charter yet. With one, 1 new power would need your yes."},
		{powers.Report{Verdict: powers.VerdictNoCharter}, "No charter yet. It adds no new power."},
		{powers.Report{Verdict: powers.VerdictNoCharter, Findings: []powers.Finding{kernel}}, "No charter yet, so nothing is inside one."},
		{powers.Report{Verdict: powers.VerdictBadCharter, CharterErr: "version is 2"}, "The charter on the default branch could not be read: version is 2"},
	} {
		if v := view(c.r); v == nil || v.Line != c.want || v.Head != "abcdef0" {
			t.Errorf("%s: %+v", c.r.Verdict, v)
		}
	}
	if v := view(powers.Report{Verdict: powers.VerdictKernel, Findings: []powers.Finding{kernel}}); len(v.Kernel) != 1 || v.Kernel[0].Where != "" {
		t.Errorf("kernel row: %+v", v)
	}
	if v := view(powers.Report{Verdict: powers.VerdictOutside, Findings: []powers.Finding{host}, More: 5, MoreOutside: 4}); v.Line != "Outside the charter: 5 new powers would need your yes." || !slices.Contains(v.Notes, "5 more findings are not listed.") {
		t.Errorf("capped report: %+v", v)
	}
	if powersViewOf(memory.Powers{ReportJSON: "{"}) != nil {
		t.Error("a report that does not decode is shown")
	}
}
