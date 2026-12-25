package preset

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// usesRe reads `uses: owner/repo@ref # version` from a workflow line.
var usesRe = regexp.MustCompile(`(?m)^\s*-?\s*uses:\s*([^@\s]+)@(\S+)(?:\s+#\s*(\S+))?`)

// TestPinsMatchCI keeps the presets' action pins in step with chuck's own
// workflows: an action pinned in both places must be pinned to the same
// SHA and version, so a bump of one copy cannot leave the other stale.
// An action chuck's workflows do not use (setup-node) has one copy only.
func TestPinsMatchCI(t *testing.T) {
	type pin struct{ ref, version string }
	presetPins := map[string]pin{}
	for _, p := range []string{checkout, setupGo, setupNode} {
		m := usesRe.FindStringSubmatch("uses: " + p)
		if m == nil || m[3] == "" {
			t.Fatalf("preset pin %q is not action@sha # version", p)
		}
		presetPins[m[1]] = pin{m[2], m[3]}
	}

	paths, err := filepath.Glob("../../.github/workflows/*.y*ml")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("found no workflows under .github/workflows")
	}
	compared := 0
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range usesRe.FindAllStringSubmatch(string(b), -1) {
			want, ok := presetPins[m[1]]
			if !ok {
				continue
			}
			compared++
			if got := (pin{m[2], m[3]}); got != want {
				t.Errorf("%s pins %s@%s # %s, the presets pin @%s # %s: bump both together",
					filepath.Base(path), m[1], got.ref, got.version, want.ref, want.version)
			}
		}
	}
	if compared == 0 {
		t.Errorf("no workflow uses any preset action (%s): nothing was compared", strings.Join(slices.Sorted(maps.Keys(presetPins)), ", "))
	}
}
