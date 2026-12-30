package repoadd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
	"github.com/showmethebots/chuck/internal/setupapp/gitseed"
)

// NewBranch is the default branch of a repo chuck creates.
const NewBranch = "main"

// What a new repo can be.
const (
	Private = "private"
	Public  = "public"
)

// FieldName is the new repo's name, which only CheckNew checks.
const FieldName = "name"

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// CheckNew is Check for creating the repo name: it has no files to guess a
// stack from, and GitHub would quietly rename one it does not like.
func (s Settings) CheckNew(c *config.Chuck, name string) Problems {
	p := s.Check(c)
	if preset.TestCommand(s.Stack) == "" {
		p[FieldStack] = "Choose node, go or static: a new repo has no files to guess from."
	}
	if s.Deploy {
		p[FieldDeploy] = "Creating a repo does not support deploy and e2e yet. Leave it off."
	}
	if !nameRe.MatchString(name) || name == "." || name == ".." || strings.HasSuffix(strings.ToLower(name), ".git") {
		p[FieldName] = "Use up to 100 letters, digits, dots, dashes and underscores, not ending in .git."
	}
	return p
}

// noFiles is a Reader of a repo with no commit: it has none of the files.
type noFiles struct{}

func (noFiles) Get(_ context.Context, path string) ([]byte, error) {
	return nil, &doctor.StatusError{Status: http.StatusNotFound, Path: path}
}

// BuildNew returns what creating owner/repo with s, private or public, would
// do. An empty repo of that name, as a creation that stopped part way
// leaves, is planned as it stands. s must pass CheckNew.
func BuildNew(ctx context.Context, rd doctor.Reader, c *config.Chuck, owner, repo string, s Settings, public bool) (*Plan, error) {
	if p := s.CheckNew(c, repo); len(p) > 0 {
		return nil, refuse("invalid settings")
	}
	if c.CodeOwner == "" {
		return nil, refuse("chuck's config names no code_owner")
	}
	var prop struct {
		Values []string `json:"allowed_values"`
	}
	err := get(ctx, rd, "/orgs/"+url.PathEscape(owner)+"/properties/schema/merge-gate", &prop)
	if err != nil && !notFound(err) {
		return nil, err
	}
	// Without the property no ruleset would gate the repo.
	if err != nil || !slices.Contains(prop.Values, s.Gate) {
		return nil, refuse("%s has no merge-gate property that can be %q: run `chuck repo org-setup` on it first (it must be an organization, not a personal account)", owner, s.Gate)
	}

	out := &Plan{
		Owner: owner, Repo: repo, Branch: NewBranch, Stack: s.Stack, New: true, Visibility: Private,
		GateAfter: s.Gate, Title: PRTitle, settings: s,
	}
	if public {
		out.Visibility = Public
	}
	out.settings.Risk = slices.Clone(s.Risk)

	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	have, err := out.readEmpty(ctx, rd, base)
	if err != nil {
		return nil, err
	}
	if err := out.render(ctx, noFiles{}, base, c.CodeOwner, out.Visibility, have); err != nil {
		return nil, err
	}
	return out, nil
}

// readEmpty reads the repo the plan would create, if it is there already,
// and returns its labels. It refuses one with commits.
func (p *Plan) readEmpty(ctx context.Context, rd doctor.Reader, base string) (map[string]int64, error) {
	var r struct {
		Visibility     string `json:"visibility"`
		AllowAutoMerge *bool  `json:"allow_auto_merge"`
	}
	if err := get(ctx, rd, base, &r); err != nil {
		if notFound(err) {
			return nil, nil
		}
		var se *doctor.StatusError
		if errors.As(err, &se) && se.Status >= 300 && se.Status < 400 {
			return nil, refuse("GitHub still sends %s/%s to a repo that was renamed or moved from there: choose another name", p.Owner, p.Repo)
		}
		return nil, err
	}
	_, err := rd.Get(ctx, base+"/commits?per_page=1")
	var se *doctor.StatusError
	switch {
	case err == nil:
		return nil, &Refusal{HasCommits: true, why: fmt.Sprintf("%s/%s already exists and has commits: set it up with `chuck repo add %s/%s`", p.Owner, p.Repo, p.Owner, p.Repo)}
	// GitHub's answer for a repo with no commit.
	case !errors.As(err, &se) || se.Status != http.StatusConflict:
		return nil, err
	case r.AllowAutoMerge == nil:
		return nil, refuse("%s/%s already exists, empty, and you cannot see its settings: that takes admin on it", p.Owner, p.Repo)
	case r.Visibility != p.Visibility:
		return nil, refuse("%s/%s already exists, empty, and is %s, not %s", p.Owner, p.Repo, r.Visibility, p.Visibility)
	}
	p.Exists, p.AutoMergeOn = true, *r.AllowAutoMerge
	if p.GateBefore, err = readGate(ctx, rd, base); err != nil {
		return nil, err
	}
	return readLabels(ctx, rd, base)
}

// Creator is a Writer that can also push the first commit of a repo that has
// none. *setupapp.Client is one.
type Creator interface {
	Writer
	PushFirst(ctx context.Context, owner, repo, branch, commit string, pack []byte) error
}

// ApplyNew creates the repo shown, a plan of BuildNew, names, as the person
// behind rd and w, and calls said as each step ends. Like Apply, it plans
// again first, writes nothing unless that plan is the one shown, and stops at
// the first step that fails. Until the seed commit is in, a new plan then
// does what is left; after it, Build and Apply do.
//
// The seed goes in under the owner gate, whatever the plan's: an org ruleset
// that requires a status check refuses the push that creates a branch, as no
// check can have run on it, and chuck's gate requires two. The owner gate
// requires none, and nothing merges under it without a person, so the repo is
// held to one gate or the other from the start.
func ApplyNew(ctx context.Context, rd doctor.Reader, w Creator, c *config.Chuck, shown *Plan, said func(Step)) (Result, error) {
	now, err := BuildNew(ctx, rd, c, shown.Owner, shown.Repo, shown.settings, shown.Visibility == Public)
	if err != nil {
		return Result{}, err
	}
	if !reflect.DeepEqual(now, shown) {
		return Result{}, ErrChanged
	}
	a := newApplier(rd, w, now)
	a.new = w

	var steps []step
	if !now.Exists {
		steps = append(steps, step{"Create the repo, " + now.Visibility, a.create})
	}
	if now.GateBefore != GateOwner {
		steps = append(steps, step{"Set merge-gate to " + GateOwner, a.setGate(GateOwner)})
	}
	if n := len(now.Labels); n > 0 {
		steps = append(steps, step{fmt.Sprintf("Make %d %s", n, plural(n, "label")), a.makeLabels})
	}
	if !now.AutoMergeOn {
		steps = append(steps, step{"Turn on Allow auto-merge", a.allowAutoMerge})
	}
	steps = append(steps, step{"Push the seed commit to " + now.Branch, a.seed})
	if now.GateAfter != GateOwner {
		steps = append(steps, step{"Set merge-gate to " + now.GateAfter, a.setGate(now.GateAfter)})
	}

	var out Result
	out.Steps, err = runSteps(ctx, steps, said)
	out.Seeded = a.seeded
	return out, err
}

func (a *applier) create(ctx context.Context) error {
	var made struct {
		Name       string `json:"name"`
		Visibility string `json:"visibility"`
	}
	err := a.w.Do(ctx, http.MethodPost, "/orgs/"+url.PathEscape(a.plan.Owner)+"/repos",
		map[string]any{"name": a.plan.Repo, "private": a.plan.Visibility == Private}, &made)
	if err == nil && (made.Name != a.plan.Repo || made.Visibility != a.plan.Visibility) {
		return fmt.Errorf("GitHub made %q, %s, instead", made.Name, made.Visibility)
	}
	return err
}

// seed pushes the plan's files as the repo's one commit, by the person
// applying.
func (a *applier) seed(ctx context.Context) error {
	planned, err := a.files()
	if err != nil {
		return err
	}
	files := map[string]string{}
	for _, f := range planned {
		files[f.Path] = f.New
	}
	var me struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := a.w.Do(ctx, http.MethodGet, "/user", nil, &me); err != nil {
		return err
	}
	if me.ID <= 0 || me.Login == "" {
		return errors.New("GitHub did not say who is signed in")
	}
	// The address GitHub gives every account, which it links to it.
	by := gitseed.Author{Name: me.Login, Email: fmt.Sprintf("%d+%s@users.noreply.github.com", me.ID, me.Login)}
	commit, pack, err := gitseed.Commit(files, by, time.Now(), a.plan.Title)
	if err != nil {
		return err
	}
	if err := a.new.PushFirst(ctx, a.plan.Owner, a.plan.Repo, a.plan.Branch, commit, pack); err != nil {
		return err
	}
	a.seeded = true

	// The gates hold the default branch, which an org can name otherwise for
	// its new repos.
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := a.w.Do(ctx, http.MethodGet, a.base, nil, &r); err != nil {
		return err
	}
	if r.DefaultBranch == a.plan.Branch {
		return nil
	}
	err = a.w.Do(ctx, http.MethodPatch, a.base, map[string]string{"default_branch": a.plan.Branch}, &r)
	if err == nil && r.DefaultBranch != a.plan.Branch {
		err = fmt.Errorf("the seed commit is in, but GitHub left %s as the default branch", r.DefaultBranch)
	}
	return err
}
