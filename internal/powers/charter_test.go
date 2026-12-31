package powers

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// chuck's own charter parses: a mistake in it would grade every pull
// request here bad-charter.
func TestShippedCharterParses(t *testing.T) {
	b, err := os.ReadFile("../../" + CharterPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCharter(b); err != nil {
		t.Fatal(err)
	}
}

var (
	ruleStart = regexp.MustCompile(`(?m)^\d+\. `)
	testName  = regexp.MustCompile("`(Test[A-Za-z0-9_]+)`")
	testFunc  = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
)

// Every rule in the charter names a test that exists, or says it has none,
// so a renamed or deleted test cannot leave a rule claiming to be held.
func TestCharterRulesNameRealTests(t *testing.T) {
	b, err := os.ReadFile("../../" + CharterPath)
	if err != nil {
		t.Fatal(err)
	}
	_, rules, ok := strings.Cut(string(b), "\n## Rules\n")
	if !ok {
		t.Fatal("the charter has no Rules section")
	}
	rules, _, _ = strings.Cut(rules, "\n## ")

	have := map[string]bool{}
	err = filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range testFunc.FindAllStringSubmatch(string(src), -1) {
			have[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	starts := ruleStart.FindAllStringIndex(rules, -1)
	if len(starts) == 0 {
		t.Fatal("the charter's Rules section has no numbered rules")
	}
	for i, s := range starts {
		end := len(rules)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		rule := rules[s[0]:end]
		first, _, _ := strings.Cut(rule, "\n")
		_, held, ok := strings.Cut(rule, "Held by:")
		if !ok {
			t.Errorf("rule %q does not say what holds it", first)
			continue
		}
		names := testName.FindAllStringSubmatch(held, -1)
		if len(names) == 0 && !strings.Contains(held, "no test") {
			t.Errorf("rule %q names no test and does not say so", first)
		}
		for _, n := range names {
			if !have[n[1]] {
				t.Errorf("rule %q names %s, which does not exist", first, n[1])
			}
		}
	}
}
