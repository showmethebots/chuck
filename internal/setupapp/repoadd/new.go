package repoadd

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/preset"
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
		return nil, err
	}
	_, err := rd.Get(ctx, base+"/commits?per_page=1")
	var se *doctor.StatusError
	switch {
	case err == nil:
		return nil, refuse("%s/%s already exists and has commits: set it up with `chuck repo add %s/%s`", p.Owner, p.Repo, p.Owner, p.Repo)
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
