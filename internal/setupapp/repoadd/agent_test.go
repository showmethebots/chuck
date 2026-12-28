package repoadd

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/preset"
)

const skillsDir = base + "/contents/" + preset.SkillsDir + "?ref=main"

// skillDirs is GitHub's listing of .claude/skills with every skill chuck
// vendors, each listed as kind.
func skillDirs(t *testing.T, kind string) []map[string]any {
	t.Helper()
	entries, err := os.ReadDir("../../../" + preset.SkillsDir)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, e := range entries {
		out = append(out, map[string]any{"name": e.Name(), "type": kind})
	}
	return out
}

// onDisk is chuck's own copy of a file.
func onDisk(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func paths(p *Plan) (out []string) {
	for _, f := range p.Files {
		out = append(out, f.Path)
	}
	return out
}

func at(path string) string { return base + "/contents/" + path + "?ref=main" }

func TestPlannedSkillsAreChucks(t *testing.T) {
	p := build(t, newRepo(), Defaults())
	planned := map[string]string{}
	for _, f := range p.Files {
		planned[f.Path] = f.New
		if strings.HasPrefix(f.Path, preset.SkillsDir+"/") != f.Vendored {
			t.Errorf("%s: vendored %v", f.Path, f.Vendored)
		}
	}
	lock := onDisk(t, preset.SkillsLock)
	if planned[preset.SkillsLock] != lock || !strings.Contains(lock, `"version": "`+p.SkillsVersion+`"`) {
		t.Errorf("lock %q, version %q", planned[preset.SkillsLock], p.SkillsVersion)
	}
	// Every file chuck has, byte for byte, and nothing else.
	var want, got []string
	err := fs.WalkDir(os.DirFS("../../.."), preset.SkillsDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			want = append(want, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for path := range planned {
		if strings.HasPrefix(path, preset.SkillsDir+"/") {
			got = append(got, path)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("skill files %q, want %q", got, want)
	}
	for _, path := range want {
		if planned[path] != onDisk(t, path) {
			t.Errorf("%s differs from chuck's", path)
		}
	}
}

func TestOwnAgentFilesAreKept(t *testing.T) {
	all := []string{preset.AgentsFile, preset.ClaudeFile, preset.ProfileFile}
	for _, have := range [][]string{{preset.AgentsFile}, {preset.ClaudeFile}, {preset.ProfileFile}, all} {
		f := newRepo()
		for _, path := range have {
			f[at(path)] = file("the repo's own\n")
		}
		// A symlink answers in another shape, and is the repo's all the same.
		if len(have) == 1 && have[0] == preset.ClaudeFile {
			f[at(preset.ClaudeFile)] = map[string]any{"type": "symlink", "target": "../x"}
		}
		p := build(t, f, Defaults())
		if !slices.Equal(p.Kept, have) {
			t.Errorf("kept %q, want %q", p.Kept, have)
		}
		for _, path := range all {
			if slices.Contains(paths(p), path) == slices.Contains(have, path) {
				t.Errorf("having %q, %s planned: %v", have, path, paths(p))
			}
		}
	}
}

func TestOnlyDifferingSkillFilesArePlanned(t *testing.T) {
	f := newRepo()
	_, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range skills {
		f[at(s.Path)] = file(string(s.Data))
	}
	f[skillsDir] = append(skillDirs(t, "dir"), map[string]any{"name": "the-repos-own", "type": "dir"})
	skill := func(p *Plan) (out []string) {
		for _, path := range paths(p) {
			if strings.HasPrefix(path, preset.SkillsDir) {
				out = append(out, path)
			}
		}
		return out
	}
	if got := skill(build(t, f, Defaults())); len(got) != 0 {
		t.Errorf("a repo at the pin: %q", got)
	}
	drifted := preset.SkillsDir + "/pr-review/SKILL.md"
	f[at(drifted)] = file("edited\n")
	p := build(t, f, Defaults())
	if got := skill(p); !slices.Equal(got, []string{drifted}) {
		t.Errorf("one drifted file: %q", got)
	}
	for _, x := range p.Files {
		if x.Path == drifted && (!x.Exists || x.Old != "edited\n" || !x.Vendored) {
			t.Errorf("%+v", x)
		}
	}
}

// A tree written through a symlink would replace the link.
func TestSkillsNotADirectory(t *testing.T) {
	for name, listing := range map[string]any{
		"the directory is a symlink": map[string]any{"type": "symlink"},
		"a skill is a symlink":       []map[string]any{{"name": "pr-review", "type": "symlink"}},
		"a skill is a file":          []map[string]any{{"name": "pr-review", "type": "file"}},
	} {
		f := newRepo()
		f[skillsDir] = listing
		p, err := Build(context.Background(), f, conf(), "acme", "app", Defaults())
		var refused *Refusal
		if p != nil || !errors.As(err, &refused) || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("%s: plan %v, err %v", name, p, err)
		}
	}
}
