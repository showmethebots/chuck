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
		old, want, data      string
		others, bare         string
		freed, held, dropped bool
		left                 bool
		odd                  string
	}{
		"rules for part of the repo": {
			old: "# API\n/api/ @team  # theirs\n\n/docs/ @Clark @docs\n", want: chuck,
			data: chuck + "# API\n/api/ @team @clark # theirs\n\n/docs/ @Clark @docs\n", others: "@team @docs",
		},
		"a narrower rule over a path chuck holds": {
			old: "/.github/workflows/ @ops\n", want: chuck, data: chuck + "/.github/workflows/ @ops @clark\n", others: "@ops",
		},
		"the owner's own rule, whatever its case": {
			old: "* @Clark\n/api/ @Clark\n", want: chuck, data: chuck + "/api/ @Clark\n", freed: true,
		},
		"rules above the owner's own": {
			old: "/.github/** @clark\n/.github/ @ops\n* @clark\n/a @team\n", want: chuck,
			data: "/.github/** @clark\n/.github/ @ops @clark\n" + chuck + "/a @team @clark\n", others: "@ops @team", freed: true,
		},
		"another's rule for every file": {
			old: "* @someone\n", want: chuck, data: chuck + "* @someone @clark\n", others: "@someone", held: true,
		},
		"every file, written otherwise": {
			old: "** @clark\n/** @clark\n/**/* @team @clark\n", want: chuck,
			data: chuck + "/**/* @team @clark\n", others: "@team", freed: true, held: true,
		},
		"rules that name nobody": {
			old: "* @clark\n/docs/ # anyone\n*\n/a @team\n", want: chuck,
			data: chuck + "/a @team @clark\n", others: "@team", bare: "/docs/ *", freed: true,
		},
		"rules that name nobody, the owner gate": {
			old: "*\n/docs/\n", want: owner, data: owner, bare: "* /docs/",
		},
		// GitHub skips a line whose owner has no @, so chuck's rule for the
		// same files has to be there too.
		"rules GitHub cannot read": {
			old: "/.claude/** clark\n", want: chuck, data: chuck + "/.claude/** clark @clark\n", others: "clark",
		},
		"one for every file, the owner gate": {
			old: "* clark\n", want: owner, data: owner + "* clark @clark\n", others: "clark",
		},
		"risk paths that are none now": {
			old: chuck + "/src/** @clark\nsrc/** @clark\n/a @clark\n", want: chuck,
			data: chuck + "src/** @clark\n/a @clark\n", dropped: true,
		},
		// Without its rule, src would be @team's too.
		"a risk path that is none now, inside another's": {
			old: "/src/ @team\n/src/** @clark\n", want: chuck,
			data: chuck + "/src/ @team @clark\n/src/** @clark\n", others: "@team", left: true,
		},
		"a risk path that is none now, the owner gate": {
			old: "/docs/ @bob\n/src/** @clark\n", want: owner,
			data: owner + "/docs/ @bob @clark\n/src/** @clark\n", others: "@bob",
		},
		"a # or a space in a pattern": {
			old: "/src/C#/ @team # C#\n/my\\ docs/ @clark\n/a\\ b # nobody\n#/c @team\n", want: chuck,
			data:   chuck + "/src/C#/ @team @clark # C#\n/my\\ docs/ @clark\n/a\\ b @clark # nobody\n#/c @team\n",
			others: "@team", odd: `/src/C#/ @team|/my\ docs/ @clark|/a\ b`,
		},
		"what an owner gate wrote": {old: owner, want: owner, data: owner},
		"what a chuck gate wrote":  {old: chuck, want: chuck, data: chuck},
		"chuck's gate to the owner's": {
			old: chuck, want: owner, data: owner + chuck,
		},
		"an owner gate over another's rules": {
			old: "* @someone\n/api/ @team\n", want: owner, data: owner + "* @someone @clark\n/api/ @team @clark\n", others: "@someone @team",
		},
		"Windows line ends, none at the end": {
			old: "/a @team\r\n/b @team", want: chuck, data: chuck + "/a @team @clark\r\n/b @team @clark", others: "@team",
		},
		"an empty file": {want: chuck, data: chuck},
	} {
		dropped := []string{"src/**"}
		got := KeepCodeowners([]byte(c.old), []byte(c.want), dropped)
		if string(got.Data) != c.data || strings.Join(got.Others, " ") != c.others || strings.Join(got.Bare, " ") != c.bare ||
			got.Freed != c.freed || got.Held != c.held || got.Dropped != c.dropped || got.Left != c.left || strings.Join(got.Odd, "|") != c.odd {
			t.Errorf("%s: %+v\n%s", name, got, got.Data)
		}
		if again := KeepCodeowners(got.Data, []byte(c.want), dropped); string(again.Data) != string(got.Data) || again.Bare != nil || again.Freed || again.Dropped {
			t.Errorf("%s, again: %+v\n%s", name, again, again.Data)
		}
	}
}

func TestAgentFilesNameOtherOwners(t *testing.T) {
	for _, gate := range []doctor.Gate{doctor.GateChuck, doctor.GateOwner} {
		for _, others := range []bool{false, true} {
			o := opts(Go)
			o.Gate, o.OtherOwners = gate, others
			fs, err := AgentFiles(o)
			if err != nil {
				t.Fatal(err)
			}
			agents, profile := string(fs[0].Data), string(fs[2].Data)
			if strings.Contains(agents, "another\nowner that") != others || strings.Contains(profile, "waits for a code owner") != others {
				t.Errorf("%s, others %t:\n%s\n%s", gate, others, agents, profile)
			}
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
		fs[CodeownersFile] = string(KeepCodeowners([]byte(old), []byte(fs[CodeownersFile]), nil).Data)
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
		// A repo's own bump of a pin is chuck's workflow still, and stays.
		bumped := strings.Replace(ci, checkout, "actions/checkout@"+strings.Repeat("a", 40)+" # v8", 1)
		if bumped == ci || !WroteCI([]byte(bumped)) || string(KeepPins([]byte(bumped), []byte(ci))) != bumped {
			t.Errorf("%s: a bumped pin:\n%s", s, bumped)
		}
		// An older pin is brought up to chuck's, v7.0.1 against v7.0 too.
		for _, v := range []string{"v2", "v7.0", "v7.0.0"} {
			older := strings.Replace(bumped, " # v8", " # "+v, 1)
			if !WroteCI([]byte(older)) || string(KeepPins([]byte(older), []byte(ci))) != ci {
				t.Errorf("%s: a pin at %s stays", s, v)
			}
		}
		for name, other := range map[string]string{
			"a comment":   "# ours\n" + ci,
			"another job": ci + "  lint:\n    runs-on: ubuntu-latest\n",
			"a step":      strings.Replace(ci, "      - run: ", "      - run: make lint\n      - run: ", 1),
			"a tag":       pinRe.ReplaceAllString(ci, "${1}v7"),
			"nothing":     "",
		} {
			if WroteCI([]byte(other)) {
				t.Errorf("%s: %s is taken for chuck's", s, name)
			}
		}
	}
}
