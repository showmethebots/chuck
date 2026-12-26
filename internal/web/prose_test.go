package web

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/memory"
)

func TestProseKeepsParagraphsAndLists(t *testing.T) {
	s := "Split #10 into three parts,\nbecause it is big.\n\n- #25: store a `discussion`\n  and stream replies\n- #26: the chat\n\nFor Clark when approving:\n1. Label the parts.\n2) Set the key.\n\nDone."
	p := proseOf(s)
	want := []proseBlock{
		{Text: "Split #10 into three parts, because it is big."},
		{Items: []string{"#25: store a `discussion` and stream replies", "#26: the chat"}},
		{Text: "For Clark when approving:"},
		{Items: []string{"Label the parts.", "Set the key."}, Ordered: true},
		{Text: "Done."},
	}
	if len(p.Head) != len(want) || len(p.Rest) != 0 {
		t.Fatalf("blocks %+v / %+v", p.Head, p.Rest)
	}
	for i := range want {
		if p.Head[i].Text != want[i].Text || strings.Join(p.Head[i].Items, "|") != strings.Join(want[i].Items, "|") || p.Head[i].Ordered != want[i].Ordered {
			t.Errorf("block %d: %+v, want %+v", i, p.Head[i], want[i])
		}
	}
	// A numbered list split by blank lines or a paragraph keeps its numbers.
	for _, s := range []string{"Plan:\n\n1. First\n\n2. Second\n\n3. Third", "1. a\n2. b\nThen:\n3. c\n4. d"} {
		var starts []int
		for _, b := range proseOf(s).Head {
			if b.Ordered {
				starts = append(starts, b.Start)
			}
		}
		if len(starts) < 2 || starts[1] < 2 {
			t.Errorf("%q: list starts %v", s, starts)
		}
	}
	// A long text shows whole blocks up to about proseShown, the rest
	// behind Show all, and is cut at a word past proseMax.
	long := proseOf(strings.Repeat("A sentence of words.\n\n", 400))
	if len(long.Head) == 0 || len(long.Rest) == 0 || len(long.Head) > proseShown/20+1 {
		t.Fatalf("head %d, rest %d", len(long.Head), len(long.Rest))
	}
	last := long.Rest[len(long.Rest)-1].Text
	if !strings.HasSuffix(last, "…") || strings.HasSuffix(last, "wor…") {
		t.Errorf("not cut at a word: %q", last)
	}
	if got := clipKeep(12, "one two three four"); got != "one two…" {
		t.Errorf("clipKeep %q", got)
	}
}

// Every place the dashboard shows an intake summary or a reason lays it
// out (#165): the inbox card's Details and reason, the item and repo
// pages, and the run page, escaped.
func TestSummariesAndReasonsAreLaidOut(t *testing.T) {
	f, _ := newActionsFixture(t)
	f.seed()
	ctx := context.Background()
	at := f.clock().Add(-time.Hour)
	repo := f.repoID("demos")
	summary := "Split it, " + hostile + ".\n\n- #25: store `x`\n- #26: the chat"
	c, err := f.store.Commit(ctx, at,
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 70, Title: "Criteria"}, To: "awaiting-approval", InputKind: "verdict", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 71, Title: "Stuck"}, To: "needs-human",
			Reason: "worker gave up:\n- no tests\n- no `go.mod`", InputKind: "verdict", Actor: "chuck"},
		memory.Change{New: &memory.Item{RepoID: repo, Kind: memory.KindIssue, Number: 72, Title: "Numbered"}, To: "needs-human",
			Reason: "1. a\n\nThen:\n\n2. b", InputKind: "verdict", Actor: "chuck"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.store.InsertRun(ctx, memory.Run{ItemID: c[0].ItemID, Stage: "intake", Image: "img", Model: "m", Credential: memory.CredentialAPIKey,
		Prompt: "p", SchemaName: "intake", Ref: "main", TokenHash: memory.HashToken("s70"), DeadlineAt: at.Add(time.Hour)}, at)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := json.Marshal(loop.IntakeVerdict{Outcome: "ready_for_approval", Summary: summary, CriteriaIDs: []string{"AC-1"}})
	if err := f.store.EndRun(ctx, run.ID, memory.RunEnd{Status: memory.RunFinished, VerdictJSON: string(v)}, at); err != nil {
		t.Fatal(err)
	}
	laidOut := `<p>Split it, &lt;script&gt;alert(1)&lt;/script&gt;.</p><ul><li>#25: store <code>x</code></li><li>#26: the chat</li></ul>`
	for path, wants := range map[string][]string{
		"/":                           {laidOut, `<div class="why"><div class="prose"><p>chuck stopped: worker gave up:</p><ul><li>no tests</li><li>no <code>go.mod</code></li></ul>`},
		"/r/showmethebots/demos/i/70": {laidOut},
		"/r/showmethebots/demos/i/71": {`<p>Why it is here:</p><p>worker gave up:</p><ul><li>no tests</li>`},
		"/r/showmethebots/demos/i/72": {`<ol><li>a</li></ol><p>Then:</p><ol start="2"><li>b</li></ol>`},
		"/r/showmethebots/demos/runs/" + itoa(run.ID): {`<h3 class="part">Summary</h3>`, laidOut, `<summary>Raw verdict</summary>`},
	} {
		body := f.get(path).Body.String()
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing %s", path, w)
			}
		}
	}
}
