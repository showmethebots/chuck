package orgsetup

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/setupapp"
)

// ownerRules is the org ruleset as showmethebots holds it: by repo name.
const ownerRules = `{"id":1,"name":"main","target":"branch","enforcement":"active","source_type":"Organization",
"bypass_actors":[{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"pull_request"}],
"conditions":{"ref_name":{"include":["~DEFAULT_BRANCH"],"exclude":[]},"repository_name":{"include":["a"],"exclude":[]}},
"rules":[{"type":"pull_request","parameters":{"required_approving_review_count":1,"require_code_owner_review":true,"require_last_push_approval":true}},{"type":"deletion"}]}`

// fake is an org: its property, rulesets and repos a and b.
type fake struct {
	property map[string]any
	sets     map[int64]map[string]any
	writes   []string
	// fail is the write GitHub refuses, as "METHOD path".
	fail string
	// drops makes a ruleset update lose its rules.
	drops bool
}

func decode(s string) (m map[string]any) {
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		panic(err)
	}
	return m
}

func newFake() *fake { return &fake{sets: map[int64]map[string]any{1: decode(ownerRules)}} }

func (f *fake) Do(_ context.Context, method, path string, in, out any) error {
	answer := func(v any) error {
		if out == nil {
			return nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, out)
	}
	path, _, _ = strings.Cut(path, "?")
	var body map[string]any
	if in != nil {
		f.writes = append(f.writes, method+" "+path)
		if f.fail == method+" "+path {
			return &setupapp.APIError{Method: method, Path: path, Status: 422, Message: "no"}
		}
		b, _ := json.Marshal(in)
		body = decode(string(b))
	}
	switch {
	case path == "/orgs/o/properties/schema/merge-gate":
		if method == http.MethodPut {
			f.property = body
			return nil
		}
		if f.property == nil {
			return &setupapp.APIError{Method: method, Path: path, Status: 404}
		}
		return answer(f.property)
	case path == "/orgs/o/rulesets":
		if method == http.MethodPost {
			body["id"] = 2
			f.sets[2] = body
			return nil
		}
		var list []any
		for id := range f.sets {
			list = append(list, map[string]any{"id": id, "source_type": "Organization"})
		}
		return answer(list)
	case strings.HasPrefix(path, "/orgs/o/rulesets/"):
		id, _ := strconv.ParseInt(filepath.Base(path), 10, 64)
		if method == http.MethodPut {
			for k, v := range body {
				f.sets[id][k] = v
			}
			if f.drops {
				f.sets[id]["rules"] = []any{}
			}
			return nil
		}
		return answer(f.sets[id])
	case path == "/orgs/o/repos":
		return answer([]any{
			map[string]any{"full_name": "o/a", "default_branch": "main"},
			map[string]any{"full_name": "o/b", "default_branch": "main"},
			map[string]any{"full_name": "o/old", "default_branch": "main", "archived": true},
		})
	case path == "/repos/o/a/rules/branches/main", path == "/repos/o/b/rules/branches/main":
		// The owner ruleset names only a until it is retargeted.
		cond, _ := f.sets[1]["conditions"].(map[string]any)
		rules := []any{}
		if strings.Contains(path, "/a/") || cond["repository_property"] != nil {
			rules = append(rules, map[string]any{"type": "deletion", "ruleset_id": 1})
		}
		return answer(rules)
	}
	return errors.New("unexpected call: " + method + " " + path)
}

var options = Options{Org: "o", ChuckAppID: 99, CIJob: "ci"}

func read(t *testing.T, f *fake) *Plan {
	t.Helper()
	p, err := Read(context.Background(), f, options)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanApplyAndRunAgain(t *testing.T) {
	f := newFake()
	p := read(t, f)
	if len(f.writes) != 0 {
		t.Fatalf("reading wrote %v", f.writes)
	}
	var out strings.Builder
	p.Print(&out)
	for _, want := range []string{"Define the org property", "Create the org ruleset chuck gate", "Retarget the org ruleset main", "o/b", `"integration_id": 99`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("plan does not say %q:\n%s", want, out.String())
		}
	}
	if !slices.Equal(p.Uncovered, []string{"o/b"}) {
		t.Errorf("uncovered %v", p.Uncovered)
	}

	var saved []byte
	changed, err := p.Apply(context.Background(), f, func(b []byte) error {
		if len(f.writes) != 0 {
			t.Error("wrote before saving")
		}
		saved = b
		return nil
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PUT /orgs/o/properties/schema/merge-gate", "POST /orgs/o/rulesets", "PUT /orgs/o/rulesets/1"}
	if !slices.Equal(f.writes, want) {
		t.Errorf("writes %v, want %v", f.writes, want)
	}
	if !slices.Equal(changed, []string{"o/b"}) {
		t.Errorf("changed %v, want o/b", changed)
	}
	if !strings.Contains(string(saved), `"repository_name"`) {
		t.Errorf("before-state lacks the old conditions:\n%s", saved)
	}
	if f.property["default_value"] != "owner" || f.property["values_editable_by"] != "org_actors" {
		t.Errorf("property %v", f.property)
	}
	// Only the owner ruleset's conditions moved.
	if f.sets[1]["name"] != "main" || len(f.sets[1]["rules"].([]any)) != 2 {
		t.Errorf("owner ruleset %v", f.sets[1])
	}

	f.writes = nil
	if again := read(t, f); len(again.Changes) != 0 {
		t.Errorf("a second run plans %v", again.Changes)
	}
}

func TestSaveFailsNothingIsWritten(t *testing.T) {
	f := newFake()
	_, err := read(t, f).Apply(context.Background(), f, func([]byte) error { return errors.New("disk full") }, io.Discard)
	if err == nil || len(f.writes) != 0 {
		t.Errorf("err %v, writes %v", err, f.writes)
	}
}

// A failed gate leaves the owner ruleset where it was.
func TestStopsAtTheFirstFailure(t *testing.T) {
	f := newFake()
	f.fail = "POST /orgs/o/rulesets"
	_, err := read(t, f).Apply(context.Background(), f, func([]byte) error { return nil }, io.Discard)
	if err == nil || slices.Contains(f.writes, "PUT /orgs/o/rulesets/1") {
		t.Errorf("err %v, writes %v", err, f.writes)
	}
}

func TestDrift(t *testing.T) {
	done := func(t *testing.T) *fake {
		f := newFake()
		if _, err := read(t, f).Apply(context.Background(), f, func([]byte) error { return nil }, io.Discard); err != nil {
			t.Fatal(err)
		}
		return f
	}
	rules := func(f *fake) []any { return f.sets[2]["rules"].([]any) }
	for _, tc := range []struct {
		name  string
		drift func(*fake)
		want  int
	}{
		{"GitHub's own extra fields", func(f *fake) {
			f.sets[2]["node_id"] = "x"
			rules(f)[0].(map[string]any)["parameters"].(map[string]any)["allowed_merge_methods"] = []any{"squash"}
			f.property["values_editable_by"] = nil
		}, 0},
		{"a stricter rule someone added", func(f *fake) {
			f.sets[2]["rules"] = append(rules(f), map[string]any{"type": "required_linear_history"})
		}, 0},
		{"a required check someone added", func(f *fake) {
			p := rules(f)[1].(map[string]any)["parameters"].(map[string]any)
			p["required_status_checks"] = append(p["required_status_checks"].([]any), map[string]any{"context": "lint", "integration_id": 15368})
			p["strict_required_status_checks_policy"] = true
		}, 0},
		{"another bypass actor", func(f *fake) {
			f.sets[2]["bypass_actors"] = append(f.sets[2]["bypass_actors"].([]any), map[string]any{"actor_id": 7, "actor_type": "Integration", "bypass_mode": "always"})
		}, 1},
		{"a rule gone", func(f *fake) { f.sets[2]["rules"] = rules(f)[:3] }, 1},
		{"disabled", func(f *fake) { f.sets[2]["enforcement"] = "disabled" }, 1},
		{"the default turned to chuck", func(f *fake) { f.property["default_value"] = "chuck" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := done(t)
			tc.drift(f)
			if p := read(t, f); len(p.Changes) != tc.want {
				t.Errorf("plans %+v, want %d changes", p.Changes, tc.want)
			}
		})
	}
}

func TestRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*fake, *Options)
		want string
	}{
		{"no owner-reviewed ruleset", func(f *fake, _ *Options) { delete(f.sets, 1) }, "no org ruleset"},
		{"two of them", func(f *fake, _ *Options) {
			m := decode(ownerRules)
			m["id"] = 3
			f.sets[3] = m
		}, "more than one"},
		{"the named one is off", func(f *fake, o *Options) {
			f.sets[1]["enforcement"], o.OwnerRuleset = "evaluate", 1
		}, "not an active"},
		{"a wrong id", func(_ *fake, o *Options) { o.OwnerRuleset = 12345 }, "no org ruleset has id 12345"},
		{"a third value", func(f *fake, _ *Options) {
			f.property = decode(`{"value_type":"single_select","allowed_values":["owner","chuck","none"]}`)
		}, "another shape"},
		{"the default is chuck before the retarget", func(f *fake, _ *Options) {
			f.property = decode(`{"value_type":"single_select","required":true,"default_value":"chuck","allowed_values":["owner","chuck"]}`)
		}, "defaults to"},
		{"no App id", func(_ *fake, o *Options) { o.ChuckAppID = 0 }, "App id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, o := newFake(), options
			tc.set(f, &o)
			_, err := Read(context.Background(), f, o)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// A change to the gate for another reason keeps the added check.
func TestRerunKeepsAddedChecks(t *testing.T) {
	f := newFake()
	save := func([]byte) error { return nil }
	if _, err := read(t, f).Apply(context.Background(), f, save, io.Discard); err != nil {
		t.Fatal(err)
	}
	p := f.sets[2]["rules"].([]any)[1].(map[string]any)["parameters"].(map[string]any)
	p["required_status_checks"] = append(p["required_status_checks"].([]any), map[string]any{"context": "lint", "integration_id": 15368})
	p["strict_required_status_checks_policy"] = true
	f.sets[2]["enforcement"] = "disabled"
	pr := f.sets[2]["rules"].([]any)[0].(map[string]any)["parameters"].(map[string]any)
	pr["allowed_merge_methods"] = []any{"squash"}
	plan := read(t, f)
	if len(plan.Changes) != 1 {
		t.Fatalf("plans %+v", plan.Changes)
	}
	b, _ := json.Marshal(plan.Changes[0].Body)
	var out strings.Builder
	plan.Print(&out)
	if !strings.Contains(out.String(), `required checks too: ["lint"]`) {
		t.Errorf("the plan does not name the kept check:\n%s", out.String())
	}
	for _, want := range []string{`"context":"lint"`, `"allowed_merge_methods":["squash"]`, `"strict_required_status_checks_policy":true`, `"context":"chuck/loop"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("sends %s, without %s", b, want)
		}
	}
}

// A retarget that GitHub answers by changing more is reported.
func TestReadBackCatchesAChange(t *testing.T) {
	f := newFake()
	f.drops = true
	_, err := read(t, f).Apply(context.Background(), f, func([]byte) error { return nil }, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "rules changed") {
		t.Errorf("err %v", err)
	}
}

// A ruleset on a named branch does not promise to bind other defaults.
func TestUnmatchedDefaultBranch(t *testing.T) {
	f := newFake()
	f.sets[1]["conditions"].(map[string]any)["ref_name"] = map[string]any{"include": []any{"refs/heads/trunk"}, "exclude": []any{}}
	p := read(t, f)
	if len(p.Uncovered) != 0 || !slices.Equal(p.Unmatched, []string{"o/b"}) {
		t.Errorf("uncovered %v, unmatched %v", p.Uncovered, p.Unmatched)
	}
	var out strings.Builder
	p.Print(&out)
	if !strings.Contains(out.String(), "may stay without this gate") {
		t.Errorf("plan:\n%s", out.String())
	}
}

// Like setupapp itself, nothing here may sign with a key.
func TestImportsNothingThatSigns(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range parsed.Imports {
			if path := strings.Trim(im.Path.Value, `"`); strings.Contains(path, ".") || strings.HasPrefix(path, "crypto") || path == "os/exec" {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}
