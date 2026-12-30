package repoadd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
)

// fakeRepo answers a plan's reads for acme/app; a path it lacks is a 404.
type fakeRepo map[string]any

func (f fakeRepo) Get(_ context.Context, path string) ([]byte, error) {
	switch v := f[path].(type) {
	case nil:
		return nil, &doctor.StatusError{Status: 404, Path: path}
	case error:
		return nil, v
	default:
		return json.Marshal(v)
	}
}

const base = "/repos/acme/app"

func newRepo() fakeRepo {
	return fakeRepo{
		base:                                 map[string]any{"default_branch": "main", "allow_auto_merge": false, "owner": map[string]any{"type": "Organization"}},
		base + "/commits?per_page=1":         []map[string]any{{"sha": "c0"}},
		base + "/contents":                   []map[string]any{{"name": "go.mod"}},
		base + "/properties/values":          []map[string]any{{"property_name": "merge-gate", "value": "owner"}},
		base + "/labels?per_page=100&page=1": []map[string]any{},
	}
}

func file(content string) map[string]any {
	return map[string]any{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))}
}

func conf() *config.Chuck {
	return &config.Chuck{CodeOwner: "clark", Builders: []config.Builder{{Name: "tinker"}}}
}

func build(t *testing.T, f fakeRepo, s Settings) *Plan {
	t.Helper()
	p, err := Build(context.Background(), f, conf(), "acme", "app", s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaults(t *testing.T) {
	d := Defaults()
	if d.Stack != "" || d.Test != "" || d.Builder != "" || d.Gate != GateChuck || len(d.Risk) != 0 || d.Deploy ||
		d.IntakeModel != "claude-opus-5-6" || d.Model != "claude-sonnet-5-6" || d.WIP != 1 || d.StaleHours != 12 {
		t.Errorf("defaults %+v", d)
	}
	if p := d.Check(conf()); len(p) != 0 {
		t.Errorf("the defaults are invalid: %v", p)
	}
}

func TestCheckReportsEveryInvalidField(t *testing.T) {
	s := Settings{
		Stack: "cobol", Test: "a\nb", Builder: "nobody", Gate: "anyone", Risk: []string{"a b", "#x"},
		Deploy: true, IntakeModel: "gpt", Model: "", WIP: 0, StaleHours: -1,
	}
	got := s.Check(conf())
	for _, f := range []string{FieldStack, FieldTest, FieldBuilder, FieldGate, FieldRisk, FieldDeploy, FieldIntakeModel, FieldModel, FieldWIP, FieldStale} {
		if got[f] == "" {
			t.Errorf("no problem for %s", f)
		}
	}
	if _, err := Build(context.Background(), newRepo(), conf(), "acme", "app", s); err == nil {
		t.Error("Build planned invalid settings")
	}
}

func TestPlanForARepoWithNothing(t *testing.T) {
	p := build(t, newRepo(), Defaults())
	var paths []string
	for _, f := range p.Files {
		paths = append(paths, f.Path)
		if f.Exists || f.Old != "" {
			t.Errorf("%s: a new file has old content", f.Path)
		}
	}
	_, skills, err := preset.Skills()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{preset.CIFile, config.LoopFile, preset.CodeownersFile}
	for _, sk := range skills {
		want = append(want, sk.Path)
	}
	want = append(want, preset.AgentsFile, preset.ClaudeFile, preset.ProfileFile)
	if !slices.Equal(paths, want) || len(p.Kept) != 0 {
		t.Errorf("files %q, kept %q", paths, p.Kept)
	}
	if p.Stack != preset.Go || p.GateBefore != "owner" || p.GateAfter != "chuck" || p.AutoMergeOn || p.Title != PRTitle || !p.Changes() {
		t.Errorf("plan %+v", p)
	}
	if slices.Contains(p.Labels, "builder:tinker") || !slices.Contains(p.Labels, "priority:p0") || !slices.Contains(p.Labels, "loop:ready") {
		t.Errorf("labels %q", p.Labels)
	}
}

// setUp is newRepo after an apply of s: what a second plan must leave alone.
func setUp(t *testing.T, s Settings) fakeRepo {
	t.Helper()
	f := newRepo()
	var labels []map[string]any
	for i, n := range labelNames(s.Builder) {
		labels = append(labels, map[string]any{"id": i + 1, "name": n})
	}
	f[base+"/labels?per_page=100&page=1"] = labels
	for _, file_ := range build(t, f, s).Files {
		f[base+"/contents/"+file_.Path+"?ref=main"] = file(file_.New)
	}
	f[skillsDir] = skillDirs(t, "dir")
	f[base] = map[string]any{"default_branch": "main", "allow_auto_merge": true, "owner": map[string]any{"type": "Organization"}}
	f[base+"/properties/values"] = []map[string]any{{"property_name": "merge-gate", "value": s.Gate}}
	return f
}

func TestSetUpRepoHasNothingToChange(t *testing.T) {
	s := Defaults()
	s.Builder = "tinker"
	f := setUp(t, s)
	p := build(t, f, s)
	if p.Changes() {
		t.Errorf("plan %+v", p)
	}
	s.WIP = 3
	p = build(t, f, s)
	if len(p.Files) != 1 || p.Files[0].Path != config.LoopFile || !p.Files[0].Exists || !strings.Contains(p.Files[0].New, `"builder:tinker": 1`) {
		t.Errorf("changing wip: %+v", p.Files)
	}
}

func TestNoPartialPlan(t *testing.T) {
	broken := &doctor.StatusError{Status: 500, Path: "x"}
	for _, path := range []string{
		base, base + "/commits?per_page=1", base + "/contents", base + "/properties/values", base + "/labels?per_page=100&page=1",
		base + "/contents/" + preset.CodeownersFile + "?ref=main",
		skillsDir, base + "/contents/" + preset.SkillsLock + "?ref=main",
		base + "/contents/" + preset.AgentsFile + "?ref=main",
	} {
		f := newRepo()
		f[path] = broken
		p, err := Build(context.Background(), f, conf(), "acme", "app", Defaults())
		if p != nil || !errors.Is(err, broken) {
			t.Errorf("%s failing: plan %v, err %v", path, p, err)
		}
	}
	f := newRepo()
	delete(f, base)
	if _, err := Build(context.Background(), f, conf(), "acme", "app", Defaults()); !errors.Is(err, ErrNoRepo) {
		t.Errorf("missing repo: %v", err)
	}
}

// A repo with no commit is refused before anything is written to it, and
// told apart, with what the Create form needs to finish it.
func TestRepoWithNoCommit(t *testing.T) {
	f := newRepo()
	f[base] = map[string]any{"default_branch": "main", "visibility": "public", "allow_auto_merge": false, "owner": map[string]any{"type": "Organization"}}
	f[base+"/commits?per_page=1"] = &doctor.StatusError{Status: http.StatusConflict, Path: base + "/commits"}
	p, err := Build(context.Background(), f, conf(), "acme", "app", Defaults())
	var refused *Refusal
	if p != nil || !errors.As(err, &refused) || !refused.NoCommits || refused.Visibility != "public" || !strings.Contains(err.Error(), "`chuck repo new acme/app`") {
		t.Errorf("plan %v, err %#v", p, err)
	}
}

// A refusal is told apart from a failed read, so the page never says GitHub
// could not be read when it answered.
func TestRefusals(t *testing.T) {
	ciPath := base + "/contents/" + preset.CIFile + "?ref=main"
	repo := func(branch, ownerType string, autoMerge any) map[string]any {
		return map[string]any{"default_branch": branch, "allow_auto_merge": autoMerge, "owner": map[string]any{"type": ownerType}}
	}
	var labels []map[string]any
	for i := range labelPage {
		labels = append(labels, map[string]any{"id": i + 1, "name": fmt.Sprint("l", i)})
	}
	for name, breakIt := range map[string]func(fakeRepo){
		"a missing repo": func(f fakeRepo) { delete(f, base) },
		"no admin":       func(f fakeRepo) { f[base] = repo("main", "Organization", nil) },
		"a user's repo":  func(f fakeRepo) { f[base] = repo("main", "User", true) },
		"an odd branch":  func(f fakeRepo) { f[base] = repo("a b", "Organization", true) },
		"a symlink":      func(f fakeRepo) { f[ciPath] = map[string]any{"type": "symlink"} },
		"a directory":    func(f fakeRepo) { f[ciPath] = []map[string]any{{"name": "x"}} },
		"too many labels": func(f fakeRepo) {
			for page := 1; page <= labelPages; page++ {
				f[fmt.Sprintf("%s/labels?per_page=%d&page=%d", base, labelPage, page)] = labels
			}
		},
	} {
		f := newRepo()
		breakIt(f)
		p, err := Build(context.Background(), f, conf(), "acme", "app", Defaults())
		var refused *Refusal
		if p != nil || !errors.As(err, &refused) {
			t.Errorf("%s: plan %v, err %v", name, p, err)
		}
	}
	c := conf()
	c.CodeOwner = ""
	var refused *Refusal
	if _, err := Build(context.Background(), newRepo(), c, "acme", "app", Defaults()); !errors.As(err, &refused) {
		t.Errorf("no code_owner: %v", err)
	}
	f := newRepo()
	f[base] = &doctor.StatusError{Status: 502, Path: base}
	if _, err := Build(context.Background(), f, conf(), "acme", "app", Defaults()); err == nil || errors.As(err, &refused) {
		t.Errorf("a failed read: %v", err)
	}
}
