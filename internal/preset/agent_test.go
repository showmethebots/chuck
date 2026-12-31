package preset

import (
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/doctor"
)

func TestSkills(t *testing.T) {
	version, files, err := Skills()
	if err != nil || version == "" || len(files) < 2 || files[0].Path != SkillsLock {
		t.Fatalf("version %q, %d files, err %v", version, len(files), err)
	}
}

// The lock hashes a SKILL.md without the line agent-skills adds to it.
func TestUnbannered(t *testing.T) {
	in := "---\nname: x\n---\n<!-- vendored from @a/b@1.0.0 — edit upstream -->\n# X\n<!-- vendored from twice -->\n"
	want := "---\nname: x\n---\n# X\n<!-- vendored from twice -->\n"
	if got := string(unbannered([]byte(in))); got != want {
		t.Errorf("got %q", got)
	}
	if in2 := "plain\n"; string(unbannered([]byte(in2))) != in2 {
		t.Error("changed a file with no banner")
	}
}

// The headings the pinned agent-skills requires of a profile whose repo
// vendors security-review, and the markers it reads as unfinished.
func TestAgentFiles(t *testing.T) {
	for _, gate := range []doctor.Gate{doctor.GateChuck, doctor.GateOwner} {
		files, err := AgentFiles(Options{Stack: Go, DefaultBranch: "main", CodeOwner: "@clark", Gate: gate, Repo: "acme/app", Visibility: "private"})
		if err != nil || len(files) != 3 || files[0].Path != AgentsFile || files[1].Path != ClaudeFile || files[2].Path != ProfileFile {
			t.Fatalf("%v %v", files, err)
		}
		agents, claude, profile := string(files[0].Data), string(files[1].Data), string(files[2].Data)
		if claude != "@AGENTS.md\n" || !strings.Contains(agents, "\n    go test ./...\n") {
			t.Errorf("%q\n%s", claude, agents)
		}
		for _, h := range []string{"Rules source", "Repo", "Mechanical checks", "Threat model", "Trust boundary", "Stack"} {
			if !strings.Contains(profile, "\n## "+h+"\n\n") {
				t.Errorf("no %q section", h)
			}
		}
		for _, m := range []string{"TODO", "<!-- fill", "REPLACE-ME"} {
			if strings.Contains(profile, m) {
				t.Errorf("profile holds %q", m)
			}
		}
		if !strings.Contains(profile, "`acme/app`, private.") || !strings.Contains(profile, "\n    go test ./...\n") {
			t.Errorf("profile:\n%s", profile)
		}
		owner := gate == doctor.GateOwner
		if strings.Contains(agents, "Every pull request waits for @clark") != owner || strings.Contains(profile, "every merge is @clark's") != owner {
			t.Errorf("%s gate:\n%s\n%s", gate, agents, profile)
		}
	}
	if _, err := AgentFiles(Options{Stack: "cobol"}); err == nil {
		t.Error("a stack with no preset")
	}
	if _, err := AgentFiles(Options{Stack: Go, Test: "a\nb"}); err == nil {
		t.Error("a test command of two lines")
	}
}
