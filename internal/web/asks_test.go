package web

import (
	"reflect"
	"testing"
)

func TestParseAskLaysOutIntakesShape(t *testing.T) {
	q := "How should the server handle checks chuck's App cannot read? The App may never hold Administration. " +
		"Options: (a) block only on checks the App can read; (b) use a saved report, and block when it is missing; (c) give the App more read permissions. Recommended: (a)."
	got := parseAsk(q)
	want := ask{
		Question: "How should the server handle checks chuck's App cannot read?",
		Context:  "The App may never hold Administration.",
		Options: []askOption{
			{Key: "a", Text: "block only on checks the App can read", Picked: true},
			{Key: "b", Text: "use a saved report, and block when it is missing"},
			{Key: "c", Text: "give the App more read permissions."},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseAsk:\n got %#v\nwant %#v", got, want)
	}
}

func TestARecommendationWithMoreToSayStays(t *testing.T) {
	got := parseAsk("What then? Options: (a) stay; (b) move. Recommended: (b), so the repo restarts.")
	if !got.Options[1].Picked || got.Options[0].Picked || got.Recommended != "" || got.Why != "So the repo restarts." {
		t.Errorf("parseAsk: %#v", got)
	}
}

func TestParseAskWithoutOptions(t *testing.T) {
	got := parseAsk("Should #96 still include the server, or close after the fix (`gollum`)? Recommended: finish #96 with the fix. If you choose this, the rest can wait.")
	if got.Question != "Should #96 still include the server, or close after the fix (`gollum`)?" || got.Context != "" || got.Options != nil ||
		got.Recommended != "finish #96 with the fix. If you choose this, the rest can wait." {
		t.Errorf("parseAsk: %#v", got)
	}
	// A question in no known shape is shown whole.
	plain := "Which repo is this for"
	if got := parseAsk(plain); got.Question != plain || got.Context != "" || got.Recommended != "" {
		t.Errorf("parseAsk(%q): %#v", plain, got)
	}
	// Letters that do not run a, b, c from the start are not options.
	odd := "Pick one? Options: (b) this; (a) that."
	if got := parseAsk(odd); got.Options != nil || got.Context != "Options: (b) this; (a) that." {
		t.Errorf("parseAsk(%q): %#v", odd, got)
	}
}

func TestAQuestionMarkInCodeDoesNotEndTheQuestion(t *testing.T) {
	got := parseAsk("Should `GET /runs?all=1` stay open, or https://x.test/a?b=c too? It is public today.")
	if got.Question != "Should `GET /runs?all=1` stay open, or https://x.test/a?b=c too?" || got.Context != "It is public today." {
		t.Errorf("parseAsk: %#v", got)
	}
}

func TestSpansMarkCode(t *testing.T) {
	got := spans("move to `needs-human` with `x` and an open ` tick")
	want := []span{{Text: "move to "}, {Text: "needs-human", Code: true}, {Text: " with "}, {Text: "x", Code: true}, {Text: " and an open ` tick"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spans:\n got %#v\nwant %#v", got, want)
	}
}
