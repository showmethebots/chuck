package powers

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
)

const root = "../.."

func chuckCharter(t *testing.T) *Charter {
	t.Helper()
	b, err := os.ReadFile(root + "/.claude/charter.md")
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseCharter(b)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Every Go file of chuck is in the kernel but the end-to-end tests, so a
// new package or a file at the root cannot be left out by accident.
func TestChuckKernelHoldsItsGoFiles(t *testing.T) {
	c := chuckCharter(t)
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, root+string(filepath.Separator)))
		switch {
		case d.IsDir() && (rel == ".git" || rel == "internal/e2e"):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(rel, ".go"):
			return nil
		}
		n++
		if !isKernel(c, rel) {
			t.Errorf("%s is not in the kernel", rel)
		}
		return nil
	})
	if err != nil || n < 100 {
		t.Errorf("walked %d Go files: %v", n, err)
	}
}

// What the charter calls kernel, loop.json holds for a person.
func TestChuckKernelIsRiskPaths(t *testing.T) {
	b, err := os.ReadFile(root + "/.claude/loop.json")
	if err != nil {
		t.Fatal(err)
	}
	l, err := config.ParseLoop(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range chuckCharter(t).Kernel {
		for _, deep := range []string{"", "a/", "a/b/"} {
			p := strings.ReplaceAll(g, "**/", deep)
			p = strings.ReplaceAll(strings.ReplaceAll(p, "**", deep+"x"), "*", "x")
			if !l.IsRiskPath(p) {
				t.Errorf("%s, of kernel glob %s, is not a risk path", p, g)
			}
		}
	}
}
