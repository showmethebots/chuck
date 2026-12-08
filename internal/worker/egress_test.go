package worker

import (
	"slices"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/egress"
)

func TestRunEgress(t *testing.T) {
	cfg := &config.Loop{
		Deploy: config.Deploy{DevURL: "https://dev.example.com:8443/app"},
		Egress: []string{"registry.npmjs.org", "GitHub.com.", "*.cloudfront.net"},
	}
	cases := []struct {
		stage config.Stage
		url   string
		want  []string
	}{
		{config.StageBuild, "https://chuck.example.com", []string{
			"github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com",
			"chuck.example.com", "registry.npmjs.org", "*.cloudfront.net",
		}},
		{config.StageValidate, "http://127.0.0.1:8080/", []string{
			"github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com",
			"127.0.0.1:8080", "dev.example.com:8443", "registry.npmjs.org", "*.cloudfront.net",
		}},
		{config.StageReview, "https://[2001:db8::1]", []string{
			"github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com",
			"[2001:db8::1]", "registry.npmjs.org", "*.cloudfront.net",
		}},
	}
	for _, c := range cases {
		got := runEgress(c.url, cfg, c.stage)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s %s:\n got %q\nwant %q", c.stage, c.url, got, c.want)
		}
		al, err := egress.ParseAllowlist(got)
		if err != nil {
			t.Errorf("%s: the run's list does not parse: %v", c.stage, err)
			continue
		}
		if !al.Allows("api.github.com", 443) {
			t.Errorf("%s: GitHub is not allowed", c.stage)
		}
		if al.Allows("attacker.example", 443) {
			t.Errorf("%s: an unlisted host is allowed", c.stage)
		}
	}
	if got := runEgress("", cfg, config.StageIntake); len(got) != len(BaseEgress)+3-1 {
		t.Errorf("no chuck URL: %q", got)
	}
}

func TestBaseEgressDoesNotAliasAcrossRuns(t *testing.T) {
	before := slices.Clone(BaseEgress)
	_ = runEgress("https://chuck.example.com", &config.Loop{Egress: []string{"a.example"}}, config.StageBuild)
	if !slices.Equal(BaseEgress, before) {
		t.Fatalf("runEgress changed BaseEgress: %q", BaseEgress)
	}
}
