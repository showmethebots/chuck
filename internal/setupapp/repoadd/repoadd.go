// Package repoadd plans and applies the setup of an existing repo for chuck
// (#115) and the creation of a new one (#144, #145): the one engine behind
// the dashboard's Set up form (#141, #142) and Create form (#143), `chuck repo
// add` and `chuck repo new`. The settings, their defaults and their validation
// live here only.
//
// A plan reads GitHub through a doctor.Reader, which can only GET, so
// planning cannot change anything. Only Apply and ApplyNew take a Writer.
package repoadd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/loop"
	"github.com/showmethebots/chuck/internal/preset"
)

// PRTitle is the title of the setup pull request.
const PRTitle = "Set up chuck"

// The values of who merges, as the merge-gate property holds them.
const (
	GateChuck = "chuck"
	GateOwner = "owner"
)

// The names of the settings, which Problems is keyed by.
const (
	FieldStack       = "stack"
	FieldTest        = "test"
	FieldBuilder     = "builder"
	FieldGate        = "gate"
	FieldRisk        = "risk"
	FieldDeploy      = "deploy"
	FieldIntakeModel = "model_intake"
	FieldModel       = "model"
	FieldWIP         = "wip"
	FieldStale       = "stale"
)

const (
	labelPage  = 100
	labelPages = 20
)

// Settings is what differs from repo to repo.
type Settings struct {
	// Stack is "" to guess it from the repo's files.
	Stack preset.Stack
	// Test is the CI test command; "" takes the stack's.
	Test string
	// Builder is "" for none.
	Builder string
	// Gate is GateChuck or GateOwner.
	Gate string
	// Risk is risk paths added to the stack's.
	Risk        []string
	Deploy      bool
	IntakeModel string
	Model       string
	WIP         int
	StaleHours  int
}

// Defaults is the settings of a repo that asks for nothing else.
func Defaults() Settings {
	return Settings{
		Gate: GateChuck, IntakeModel: preset.DefaultIntakeModel, Model: preset.DefaultModel,
		WIP: preset.DefaultWIP, StaleHours: preset.DefaultStaleHours,
	}
}

// Problems is what is wrong with each invalid setting, by field name.
type Problems map[string]string

// Check reports every invalid setting at once. c names the builders.
func (s Settings) Check(c *config.Chuck) Problems {
	p := Problems{}
	if s.Stack != "" && preset.TestCommand(s.Stack) == "" {
		p[FieldStack] = "Choose " + preset.Choices + ", or leave it to be guessed."
	}
	if s.Test != "" {
		if err := preset.CheckTest(s.Test); err != nil {
			p[FieldTest] = "Use one line, with no ${{ }} expression."
		}
	}
	if s.Builder != "" {
		if _, ok := c.Builder(s.Builder); !ok {
			p[FieldBuilder] = fmt.Sprintf("chuck's config lists no builder named %q.", s.Builder)
		}
	}
	if s.Gate != GateChuck && s.Gate != GateOwner {
		p[FieldGate] = "Choose chuck or owner."
	}
	var bad []string
	for _, g := range s.Risk {
		if err := preset.CheckRisk(g); err != nil {
			bad = append(bad, err.Error())
		}
	}
	if len(bad) > 0 {
		p[FieldRisk] = strings.Join(bad, "; ")
	}
	if s.Deploy {
		p[FieldDeploy] = "Deploy and e2e cannot be set up here yet. Leave it off for a merge-only repo."
	}
	if !config.IsModel(s.IntakeModel) {
		p[FieldIntakeModel] = "Use a Claude model id, like " + preset.DefaultIntakeModel + "."
	}
	if !config.IsModel(s.Model) {
		p[FieldModel] = "Use a Claude model id, like " + preset.DefaultModel + "."
	}
	if s.WIP < 1 {
		p[FieldWIP] = "Use a whole number, at least 1."
	}
	if s.StaleHours < 1 {
		p[FieldStale] = "Use a whole number of hours, at least 1."
	}
	return p
}

// File is one file of the setup pull request that differs from the repo's.
type File struct {
	Path string
	// Exists says the repo has the file now, holding Old.
	Exists   bool
	Old, New string
	// Vendored says the file is one of the skills, as chuck vendors them,
	// which a plan names without showing.
	Vendored bool
}

// Plan is everything an apply would change.
type Plan struct {
	Owner, Repo string
	Branch      string
	// New is a repo with no commit yet (BuildNew): its files are one seed
	// commit pushed to Branch, not a pull request.
	New bool
	// Exists says a New repo is on GitHub already, empty. Visibility is
	// what a New repo has, or will be made with.
	Exists     bool
	Visibility string
	Stack      preset.Stack
	Files      []File
	// Kept is the repo's own CI and agent files, which a setup leaves alone.
	Kept []string
	// Notes says what of the repo's own the plan keeps or drops that the
	// person should know before applying it.
	Notes []string
	// SkillsVersion is the agent-skills version of the vendored files.
	SkillsVersion string
	// Labels are the labels to be made.
	Labels []string
	// GateBefore is "" when the repo has no merge-gate value.
	GateBefore, GateAfter string
	// AutoMergeOn says Allow auto-merge is on already.
	AutoMergeOn bool
	Title       string
	// Pins are the labels among Labels whose ids Apply adds to loop.json
	// once it has made them: GitHub gives a label its id only then.
	Pins []string

	// settings and options are what Build planned from, which Apply plans
	// and renders with again.
	settings Settings
	options  preset.Options
	// riskGone is the risk paths the repo's loop.json has and the new one
	// has not.
	riskGone []string
}

// Changes reports whether an apply would change anything.
func (p *Plan) Changes() bool {
	return p.New || len(p.Files) > 0 || len(p.Labels) > 0 || p.GateBefore != p.GateAfter || !p.AutoMergeOn
}

// labelNames is every label a setup makes.
func labelNames(builder string) []string {
	var names []string
	if builder != "" {
		names = append(names, "builder:"+builder)
	}
	names = append(names, "priority:p0", "priority:p1", "priority:p2", "priority:p3")
	add := func(n string) {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, n := range []string{loop.LabelIntake, loop.LabelReady, loop.LabelApproveMerge, loop.LabelApproveProd} {
		add(n)
	}
	for _, s := range loop.States {
		add(loop.StateLabel(s))
	}
	return names
}

func notFound(err error) bool {
	var se *doctor.StatusError
	return errors.As(err, &se) && se.Status == http.StatusNotFound
}

func get(ctx context.Context, rd doctor.Reader, path string, out any) error {
	b, err := rd.Get(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// Refusal is why Build gives no plan when no read failed: asking again
// gives the same answer until the settings, the repo, chuck's config or the
// person's access changes. Every other error of Build is a failed read.
type Refusal struct {
	why string
	// HasCommits says the repo to create is there already, with commits: it
	// is Build's to plan, not BuildNew's.
	HasCommits bool
	// NoCommits says the repo to set up has no commit: it is BuildNew's to
	// plan, not Build's. Visibility is then what the repo is.
	NoCommits  bool
	Visibility string
}

func (r *Refusal) Error() string { return r.why }

// refuse escapes the whole reason: it can hold a name from the repo, and the
// CLI prints it as it is.
func refuse(format string, args ...any) error {
	return &Refusal{why: oneLine(fmt.Sprintf(format, args...))}
}

// ErrNoRepo is a repo GitHub does not show to the person asking.
var ErrNoRepo = refuse("the repo does not exist, or you cannot see it through chuck-setup")

// Build reads owner/repo and returns what setting it up with s would
// change. It returns no plan at all unless every read succeeds. s must
// pass Check.
func Build(ctx context.Context, rd doctor.Reader, c *config.Chuck, owner, repo string, s Settings) (*Plan, error) {
	if p := s.Check(c); len(p) > 0 {
		return nil, refuse("invalid settings")
	}
	if c.CodeOwner == "" {
		return nil, refuse("chuck's config names no code_owner")
	}
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	var r struct {
		DefaultBranch string `json:"default_branch"`
		Visibility    string `json:"visibility"`
		// Nil when the person may not see the repo's settings.
		AllowAutoMerge *bool `json:"allow_auto_merge"`
		Owner          struct {
			Type string `json:"type"`
		} `json:"owner"`
	}
	if err := get(ctx, rd, base, &r); err != nil {
		if notFound(err) {
			return nil, ErrNoRepo
		}
		return nil, err
	}
	if r.AllowAutoMerge == nil {
		return nil, refuse("you cannot see this repo's settings: setting it up takes admin on it")
	}
	if r.Owner.Type == "User" {
		return nil, refuse("only an organization's repo has a merge-gate property to set")
	}
	// A setup is a pull request, which takes a commit to open against. Said
	// here, before an apply has made labels and set the gate.
	if empty, err := noCommits(ctx, rd, base); err != nil {
		return nil, err
	} else if empty {
		return nil, &Refusal{NoCommits: true, Visibility: r.Visibility,
			why: fmt.Sprintf("%s/%s has no commit yet: `chuck repo new %s/%s` makes its first", owner, repo, owner, repo)}
	}
	// Apply commits to HeadBranch, which must never be the default branch.
	if strings.EqualFold(r.DefaultBranch, HeadBranch) {
		return nil, refuse("the default branch is %s, which the setup pull request needs for its own", HeadBranch)
	}
	out := &Plan{
		Owner: owner, Repo: repo, Branch: r.DefaultBranch, Stack: s.Stack,
		GateAfter: s.Gate, AutoMergeOn: *r.AllowAutoMerge, Title: PRTitle, settings: s,
	}
	out.settings.Risk = slices.Clone(s.Risk)

	if out.Stack == "" {
		var root []struct {
			Name string `json:"name"`
		}
		// A repo with no files may answer 404.
		if err := get(ctx, rd, base+"/contents", &root); err != nil && !notFound(err) {
			return nil, err
		}
		var names []string
		for _, e := range root {
			names = append(names, e.Name)
		}
		out.Stack = preset.Guess(names)
	}

	gate, err := readGate(ctx, rd, base)
	if err != nil {
		return nil, err
	}
	out.GateBefore = gate

	have, err := readLabels(ctx, rd, base)
	if err != nil {
		return nil, err
	}
	if err := out.render(ctx, rd, base, c.CodeOwner, r.Visibility, have); err != nil {
		return nil, err
	}
	return out, nil
}

// noCommits reads whether the repo has none, which GitHub answers with 409.
func noCommits(ctx context.Context, rd doctor.Reader, base string) (bool, error) {
	_, err := rd.Get(ctx, base+"/commits?per_page=1")
	var se *doctor.StatusError
	if errors.As(err, &se) && se.Status == http.StatusConflict {
		return true, nil
	}
	return false, err
}

// readGate is the repo's merge-gate value, "" when it has none.
func readGate(ctx context.Context, rd doctor.Reader, base string) (string, error) {
	var props []struct {
		Name  string `json:"property_name"`
		Value any    `json:"value"`
	}
	if err := get(ctx, rd, base+"/properties/values", &props); err != nil {
		return "", err
	}
	for _, p := range props {
		if v, ok := p.Value.(string); ok && p.Name == "merge-gate" {
			return v, nil
		}
	}
	return "", nil
}

// readLabels is the id of each label the repo has, by its name in lower case.
func readLabels(ctx context.Context, rd doctor.Reader, base string) (map[string]int64, error) {
	have := map[string]int64{}
	for page := 1; ; page++ {
		var l []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		if err := get(ctx, rd, fmt.Sprintf("%s/labels?per_page=%d&page=%d", base, labelPage, page), &l); err != nil {
			return nil, err
		}
		for _, x := range l {
			have[strings.ToLower(x.Name)] = x.ID
		}
		if len(l) < labelPage {
			return have, nil
		}
		if page == labelPages {
			return nil, refuse("the repo has more labels than chuck reads")
		}
	}
}

// render plans the labels missing from have, and every file rd shows the
// repo to lack or to hold with other content.
func (p *Plan) render(ctx context.Context, rd doctor.Reader, base, codeOwner, visibility string, have map[string]int64) error {
	s := p.settings
	pins := map[string]int64{}
	for _, name := range labelNames(s.Builder) {
		// loop.json pins the labels the builder counts.
		pinned := s.Builder != "" && (name == "builder:"+s.Builder || strings.HasPrefix(name, "priority:"))
		id, ok := have[name]
		if !ok {
			p.Labels = append(p.Labels, name)
			if pinned {
				p.Pins = append(p.Pins, name)
			}
			continue
		}
		if pinned {
			pins[name] = id
		}
	}

	gate := doctor.GateChuck
	if s.Gate == GateOwner {
		gate = doctor.GateOwner
	}
	p.options = preset.Options{
		Stack: p.Stack, DefaultBranch: p.Branch, CodeOwner: codeOwner, Gate: gate,
		Test: s.Test, Risk: s.Risk, Builder: s.Builder, IntakeModel: s.IntakeModel, Model: s.Model,
		WIP: s.WIP, StaleHours: s.StaleHours, Labels: pins,
		Repo: p.Owner + "/" + p.Repo, Visibility: visibility,
	}
	files, err := preset.Files(p.options)
	// Files reads nothing, so what it rejects is no failed read.
	if err != nil {
		return refuse("%v", err)
	}
	for _, f := range files {
		add := p.addLoop
		switch f.Path {
		case preset.CIFile:
			add = p.addCI
		case preset.CodeownersFile:
			add = p.addCodeowners
		}
		if err := add(ctx, rd, base, f); err != nil {
			return err
		}
	}
	if err := p.addSkills(ctx, rd, base); err != nil {
		return err
	}
	return p.addAgentFiles(ctx, rd, base)
}

// add puts f in the plan unless the repo has it already.
func (p *Plan) add(ctx context.Context, rd doctor.Reader, base string, f preset.File, vendored bool) error {
	old, exists, err := readFile(ctx, rd, base, f.Path, p.Branch)
	if err != nil {
		return err
	}
	if exists && old == string(f.Data) {
		return nil
	}
	p.Files = append(p.Files, File{Path: f.Path, Exists: exists, Old: old, New: string(f.Data), Vendored: vendored})
	return nil
}

// addSkills plans the lock and every skill file that differs from chuck's.
func (p *Plan) addSkills(ctx context.Context, rd doctor.Reader, base string) error {
	version, files, err := preset.Skills()
	if err != nil {
		return refuse("%v", err)
	}
	p.SkillsVersion = version

	// One listing says which skills the repo has, so a repo with none is
	// not read file by file.
	var dir []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	if err := get(ctx, rd, base+"/contents/"+preset.SkillsDir+"?ref="+url.QueryEscape(p.Branch), &dir); err != nil && !notFound(err) {
		// A file or a symlink answers with an object.
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Value == "object" {
			return refuse("%s is not a directory, so the skills cannot be written there", preset.SkillsDir)
		}
		return err
	}
	have := map[string]string{}
	for _, e := range dir {
		have[e.Name] = e.Type
	}

	for _, f := range files {
		name, under := strings.CutPrefix(f.Path, preset.SkillsDir+"/")
		if !under {
			// The lock: its hashes are what say which files these are.
			if err := p.add(ctx, rd, base, f, false); err != nil {
				return err
			}
			continue
		}
		skill, _, _ := strings.Cut(name, "/")
		switch kind, ok := have[skill]; {
		case !ok:
			p.Files = append(p.Files, File{Path: f.Path, New: string(f.Data), Vendored: true})
		case kind != "dir":
			// Writing under a symlink would replace it.
			return refuse("%s/%s is not a directory, so the skill cannot be written there", preset.SkillsDir, skill)
		default:
			if err := p.add(ctx, rd, base, f, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// addAgentFiles plans each agent file the repo lacks. One it has holds the
// repo's own rules, so it is kept whatever it holds.
func (p *Plan) addAgentFiles(ctx context.Context, rd doctor.Reader, base string) error {
	files, err := preset.AgentFiles(p.options)
	if err != nil {
		return refuse("%v", err)
	}
	for _, f := range files {
		// Only whether it is there: a symlink answers in another shape.
		_, err := rd.Get(ctx, base+"/contents/"+f.Path+"?ref="+url.QueryEscape(p.Branch))
		switch {
		case err == nil:
			p.Kept = append(p.Kept, f.Path)
		case notFound(err):
			p.Files = append(p.Files, File{Path: f.Path, New: string(f.Data)})
		default:
			return err
		}
	}
	return nil
}

// readFile reads a file on branch; exists is false when the repo has none.
func readFile(ctx context.Context, rd doctor.Reader, base, path, branch string) (content string, exists bool, err error) {
	var f struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := get(ctx, rd, base+"/contents/"+(&url.URL{Path: path}).EscapedPath()+"?ref="+url.QueryEscape(branch), &f); err != nil {
		if notFound(err) {
			return "", false, nil
		}
		// A directory answers with its list.
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Value == "array" {
			return "", false, refuse("%s is not a file chuck can read", path)
		}
		return "", false, err
	}
	// GitHub sends no content for a symlink out of the repo, a submodule or
	// a file over 1 MB.
	if f.Type != "file" || f.Encoding != "base64" {
		return "", false, refuse("%s is not a file chuck can read", path)
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", oneLine(path), err)
	}
	return string(b), true, nil
}
