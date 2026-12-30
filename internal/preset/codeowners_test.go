package preset

import (
	"context"
	"strings"
	"testing"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

func TestKeepCodeowners(t *testing.T) {
	const chuck, owner = "/.claude/** @clark\n/.github/** @clark\n", "* @clark\n"
	for name, c := range map[string]struct {
		old, want, data    string
		named, freed, held bool
	}{
		"rules for part of the repo": {
			"# API\n/api/ @team  # theirs\n\n/docs/\n", chuck,
			chuck + "# API\n/api/ @team @clark # theirs\n\n/docs/ @clark\n", true, false, false,
		},
		"a narrower rule over a path chuck holds": {
			"/.github/workflows/ @ops\n", chuck, chuck + "/.github/workflows/ @ops @clark\n", true, false, false,
		},
		"the owner's own rule, whatever its case": {
			"* @Clark\n/api/ @Clark\n", chuck, chuck + "/api/ @Clark\n", false, true, false,
		},
		"another's rule for every file": {
			"* @someone\n", chuck, chuck + "* @someone @clark\n", true, false, true,
		},
		"what an owner gate wrote": {owner, owner, owner, false, false, false},
		"what a chuck gate wrote":  {chuck, chuck, chuck, false, false, false},
		"chuck's gate to the owner's": {
			chuck, owner, owner + chuck, false, false, false,
		},
		"an owner gate over another's rules": {
			"* @someone\n/api/ @team\n", owner, "* @someone @clark\n/api/ @team @clark\n", true, false, false,
		},
		"Windows line ends, none at the end": {
			"/a @team\r\n/b @team", chuck, chuck + "/a @team @clark\r\n/b @team @clark", true, false, false,
		},
		"an empty file": {"", chuck, chuck, false, false, false},
	} {
		got := KeepCodeowners([]byte(c.old), []byte(c.want))
		if string(got.Data) != c.data || got.Named != c.named || got.Freed != c.freed || got.Held != c.held {
			t.Errorf("%s: %+v\n%s", name, got, got.Data)
		}
		if again := KeepCodeowners(got.Data, []byte(c.want)); string(again.Data) != string(got.Data) || again.Named || again.Freed {
			t.Errorf("%s, again: %+v\n%s", name, again, again.Data)
		}
	}
}

// Whatever rules a repo had, doctor finds the code owner on every path it
// asks about once they are kept.
func TestDoctorPassesOnKeptCodeowners(t *testing.T) {
	const old = "* @someone\n*.go @gophers\n/.github/workflows/ @ops\n.claude/\n/infra/** @ops # theirs\n"
	for _, gate := range []doctor.Gate{doctor.GateChuck, doctor.GateOwner} {
		o := opts(Go)
		o.Gate, o.Risk = gate, []string{"infra/**"}
		fs := files(t, o)
		fs[CodeownersFile] = string(KeepCodeowners([]byte(old), []byte(fs[CodeownersFile])).Data)
		rep := doctor.Run(context.Background(), repo(gate, fs), doctor.Options{
			Owner: "o", Repo: "r", CodeOwner: "clark", Gate: gate, ChuckAppID: 77, Chuck: &config.Chuck{},
		})
		n := 0
		for _, r := range rep.Rows {
			if strings.HasPrefix(r.Check, "CODEOWNERS") {
				if n++; r.Status != doctor.Pass {
					t.Errorf("%s: %s %s", r.Check, r.Status, r.Detail)
				}
			}
		}
		if n != 3 {
			t.Errorf("%d CODEOWNERS rows", n)
		}
	}
}

func TestWroteCI(t *testing.T) {
	for _, s := range All {
		o := opts(s)
		o.Test, o.DefaultBranch = `make "a" - run: x`, "trunk"
		ci := files(t, o)[CIFile]
		if !WroteCI([]byte(ci)) {
			t.Errorf("%s: not known as chuck's:\n%s", s, ci)
		}
		for name, other := range map[string]string{
			"a comment":   "# ours\n" + ci,
			"another job": ci + "  lint:\n    runs-on: ubuntu-latest\n",
			"a step":      strings.Replace(ci, "      - run: ", "      - run: make lint\n      - run: ", 1),
			"a pin":       strings.Replace(ci, "actions/checkout@", "actions/checkout@0", 1),
			"nothing":     "",
		} {
			if WroteCI([]byte(other)) {
				t.Errorf("%s: %s is taken for chuck's", s, name)
			}
		}
	}
}
