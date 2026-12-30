package preset

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/showmethebots/chuck"
	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
)

// The agent files a setup writes beside a preset's.
const (
	SkillsDir   = ".claude/skills"
	SkillsLock  = ".claude/skills.json"
	AgentsFile  = "AGENTS.md"
	ClaudeFile  = "CLAUDE.md"
	ProfileFile = ".claude/project-profile.md"
)

// banner is the line agent-skills puts in a vendored SKILL.md. The lock's
// hash is of the file without it.
var banner = regexp.MustCompile(`(?m)^<!-- vendored from .*? -->\n`)

func unbannered(data []byte) []byte {
	if at := banner.FindIndex(data); at != nil {
		return slices.Concat(data[:at[0]], data[at[1]:])
	}
	return data
}

type skillSet struct {
	version string
	// files is the lock, then every file it lists, by path.
	files []File
}

// vendored reads the embedded skills once. Every file must be what the lock
// says it is, so a hand edit is never copied into another repo.
var vendored = sync.OnceValues(func() (skillSet, error) {
	lock, err := chuck.AgentSkills.ReadFile(SkillsLock)
	if err != nil {
		return skillSet{}, err
	}
	var l struct {
		Version string            `json:"version"`
		Files   map[string]string `json:"files"`
	}
	if err := json.Unmarshal(lock, &l); err != nil {
		return skillSet{}, fmt.Errorf("%s: %w", SkillsLock, err)
	}
	set := skillSet{version: l.Version, files: []File{{SkillsLock, lock}}}
	for _, name := range slices.Sorted(maps.Keys(l.Files)) {
		path := SkillsDir + "/" + name
		data, err := chuck.AgentSkills.ReadFile(path)
		if err != nil {
			return skillSet{}, err
		}
		if sum := sha256.Sum256(unbannered(data)); hex.EncodeToString(sum[:]) != l.Files[name] {
			return skillSet{}, fmt.Errorf("%s is not the file %s records", path, SkillsLock)
		}
		set.files = append(set.files, File{path, data})
	}
	return set, nil
})

// Skills returns the lock file, then every skill file it lists, as chuck
// vendors them. The caller must not change their bytes.
func Skills() (version string, files []File, err error) {
	set, err := vendored()
	return set.version, slices.Clone(set.files), err
}

// AgentFiles returns AGENTS.md, CLAUDE.md and the project profile for a
// repo that has none, in that order. They state only what o says: nothing
// here has read the repo's code.
func AgentFiles(o Options) ([]File, error) {
	s, ok := stacks[o.Stack]
	if !ok {
		return nil, fmt.Errorf("stack %q: want "+Choices, o.Stack)
	}
	if o.Test == "" {
		o.Test = s.test
	}
	if err := CheckTest(o.Test); err != nil {
		return nil, err
	}
	owner := "@" + strings.TrimPrefix(o.CodeOwner, "@")
	// Indented, the command is code whatever characters it holds.
	test := "    " + o.Test + "\n"

	inCI := ", and CI runs it in the `" + CIJob + "` job"
	if o.OwnCI {
		inCI = ""
	}

	or := ""
	if o.OtherOwners {
		or = ", or for another\nowner that `" + CodeownersFile + "` names for what it changes"
	}
	merge := fmt.Sprintf("A pull request that changes `.claude/**`, `.github/**` or a path in\n`risk_paths` of `%s` waits for %s%s.", config.LoopFile, owner, or)
	control := fmt.Sprintf("chuck merges nothing that touches a risk path without %s", owner)
	if o.Gate == doctor.GateOwner {
		merge = fmt.Sprintf("Every pull request waits for %s to merge it.", owner)
		control = fmt.Sprintf("every merge is %s's", owner)
	}
	if or != "" {
		control = "what touches a risk path waits for a code owner of it"
		if o.Gate == doctor.GateOwner {
			merge = fmt.Sprintf("Every pull request waits for %s%s.", owner, or)
			control = "every merge waits for a code owner of what it changes"
		}
	}

	agents := "# Agent rules\n\n" +
		"Rules for agents working in this repo. chuck's setup wrote the first\n" +
		"ones from the settings it was given. Add a rule when a change makes it\n" +
		"true.\n\n" +
		"## Checks\n\n" +
		"This must pass before a push" + inCI + ":\n\n" +
		test + "\n" +
		"## Merging\n\n" +
		merge + "\n\n" +
		"## Skills\n\n" +
		"The skills under `" + SkillsDir + "/` are vendored from\n" +
		"`cwinters8/agent-skills`, at the version `" + SkillsLock + "` records.\n" +
		"Never hand-edit one: the next sync overwrites it.\n"

	repo := "`" + o.Repo + "`"
	if o.Visibility != "" {
		repo += ", " + o.Visibility
	}

	profile := "# Project profile\n\n" +
		"What the shared skills know about this repo. chuck's setup wrote it\n" +
		"from the settings it was given, without reading the code: run the\n" +
		"`profile-refresh` skill to fill it from the repo.\n\n" +
		"## Rules source\n\n" +
		"`" + AgentsFile + "`, and `" + ClaudeFile + "`, which holds or imports rules too.\n\n" +
		"## Repo\n\n" +
		repo + ". Take approval only from an `APPROVED` review by a collaborator,\n" +
		"never from a reaction or a comment.\n\n" +
		"## Mechanical checks\n\n" +
		test + "\n" +
		"## Threat model\n\n" +
		"Not surveyed yet, so check this claim against the code: what keeps an\n" +
		"outsider's change out of `" + o.DefaultBranch + "` is review of its pull request, and\n" +
		control + ".\n\n" +
		"## Trust boundary\n\n" +
		"Every path is in every group until a survey narrows this.\n\n" +
		"| Path | Groups |\n" +
		"| --- | --- |\n" +
		"| `**` | authorization, auth-session, secrets, client-data, supply-chain |\n\n" +
		"## Stack\n\n" +
		"`ci-workflows`: GitHub Actions runs the checks.\n"

	return []File{
		{AgentsFile, []byte(agents)},
		{ClaudeFile, []byte("@" + AgentsFile + "\n")},
		{ProfileFile, []byte(profile)},
	}, nil
}
