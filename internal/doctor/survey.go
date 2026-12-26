package doctor

// The dashboard's Repos page (#140): every repo the chuck-setup App can see
// for one person, each with its merge gate, its builders and doctor's report.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/showmethebots/chuck/internal/config"
)

const (
	// surveyPage is how many installations or repos one list read asks for,
	// and surveyPages bounds how many of those reads one list takes.
	surveyPage  = 100
	surveyPages = 50
	// surveyWorkers is how many repos are read at once.
	surveyWorkers = 8
	// mergeGateProperty is the org custom property that picks a repo's gate
	// (orgsetup.Property).
	mergeGateProperty = "merge-gate"
)

// SurveyOptions is what a survey holds every repo to.
type SurveyOptions struct {
	// CodeOwner is the login CODEOWNERS must name.
	CodeOwner string
	// ChuckAppIDs is chuck's App id by the lowercased owner it serves.
	ChuckAppIDs map[string]int64
	// Chuck is config/chuck.yaml, for the builders a loop.json names.
	Chuck *config.Chuck
}

// Seen is one repo the App can see.
type Seen struct {
	Owner, Name string
	// MergeGate is the repo's merge-gate property, "" when it has none.
	MergeGate string
	// RootFiles names what is at the root of the default branch, which a
	// setup guesses the stack from; nil when it was not read.
	RootFiles []string
	// Report is doctor's report; nil when a read failed, so that nothing
	// half read is ever taken for a result.
	Report *Report
}

// Survey is one reading of every repo.
type Survey struct {
	Repos []Seen
	// ListErr is why the list of repos is incomplete; nil when it is whole.
	ListErr error
}

// Finished reports that every repo was listed and read.
func (s Survey) Finished() bool {
	if s.ListErr != nil {
		return false
	}
	for _, r := range s.Repos {
		if r.Report == nil {
			return false
		}
	}
	return true
}

// ReadOne surveys one repo of an organization, as ReadAll surveys each. rd
// must read with the person's user access token. It only reads.
func ReadOne(ctx context.Context, rd Reader, owner, name string, opt SurveyOptions) Seen {
	l := listedRepo{Name: name}
	l.Owner.Login, l.Owner.Type = owner, "Organization"
	return readRepo(ctx, rd, l, opt)
}

type listedRepo struct {
	Name  string `json:"name"`
	Owner struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"owner"`
}

// ReadAll surveys every repo the person behind rd can see through the App.
// rd must read with that person's user access token: the list of
// installations is theirs. It only reads.
func ReadAll(ctx context.Context, rd Reader, opt SurveyOptions) Survey {
	listed, err := listRepos(ctx, rd)
	out := Survey{Repos: make([]Seen, len(listed)), ListErr: err}
	var wg sync.WaitGroup
	slots := make(chan struct{}, surveyWorkers)
	for i, l := range listed {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			// A panic here would end the process before the person's token is
			// revoked, so it only leaves this repo unread.
			defer func() {
				if p := recover(); p != nil {
					out.Repos[i] = Seen{Owner: l.Owner.Login, Name: l.Name}
				}
			}()
			out.Repos[i] = readRepo(ctx, rd, l, opt)
		}()
	}
	wg.Wait()
	return out
}

// listRepos lists the repos of every installation the person can see. It
// returns what it read along with the first failure.
func listRepos(ctx context.Context, rd Reader) ([]listedRepo, error) {
	type installation struct {
		ID          int64   `json:"id"`
		SuspendedAt *string `json:"suspended_at"`
	}
	var ids []int64
	var failed error
	for page := 1; ; page++ {
		var l struct {
			Installations []installation `json:"installations"`
		}
		if err := getJSON(ctx, rd, fmt.Sprintf("/user/installations?per_page=%d&page=%d", surveyPage, page), &l); err != nil {
			failed = err
			break
		}
		for _, in := range l.Installations {
			// A suspended installation lets the App see nothing.
			if in.SuspendedAt == nil {
				ids = append(ids, in.ID)
			}
		}
		if len(l.Installations) < surveyPage {
			break
		}
		if page == surveyPages {
			failed = errors.New("more installations than chuck reads")
			break
		}
	}
	var out []listedRepo
	seen := map[string]bool{}
	for _, id := range ids {
		for page := 1; ; page++ {
			var l struct {
				Repositories []listedRepo `json:"repositories"`
			}
			err := getJSON(ctx, rd, fmt.Sprintf("/user/installations/%d/repositories?per_page=%d&page=%d", id, surveyPage, page), &l)
			if err != nil {
				failed = errors.Join(failed, err)
				break
			}
			for _, r := range l.Repositories {
				key := strings.ToLower(r.Owner.Login + "/" + r.Name)
				if r.Owner.Login != "" && r.Name != "" && !seen[key] {
					seen[key] = true
					out = append(out, r)
				}
			}
			if len(l.Repositories) < surveyPage {
				break
			}
			if page == surveyPages {
				failed = errors.Join(failed, errors.New("more repos than chuck reads"))
				break
			}
		}
	}
	return out, failed
}

func getJSON(ctx context.Context, rd Reader, path string, out any) error {
	b, err := rd.Get(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

// failureReader notes a read that failed, as opposed to one GitHub
// answered: 404 is an absent thing and 403 one the sign-in may not see,
// which doctor reports in its rows. A rate limit must reach it as 429.
type failureReader struct {
	rd     Reader
	failed bool
}

func (f *failureReader) Get(ctx context.Context, path string) ([]byte, error) {
	b, err := f.rd.Get(ctx, path)
	var se *StatusError
	if err != nil && (!errors.As(err, &se) || se.Status == 401 || se.Status == 429 || se.Status >= 500) {
		f.failed = true
	}
	return b, err
}

// readRepo reads one repo. One goroutine at a time uses its failureReader.
func readRepo(ctx context.Context, rd Reader, l listedRepo, opt SurveyOptions) Seen {
	s := Seen{Owner: l.Owner.Login, Name: l.Name}
	f := &failureReader{rd: rd}
	// Only an organization's repos have custom properties.
	if l.Owner.Type != "User" {
		var props []struct {
			Name  string `json:"property_name"`
			Value any    `json:"value"`
		}
		path := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Name) + "/properties/values"
		if err := getJSON(ctx, f, path, &props); err != nil {
			return s
		}
		for _, p := range props {
			if v, ok := p.Value.(string); ok && p.Name == mergeGateProperty {
				s.MergeGate = v
			}
		}
	}
	rep := Run(ctx, f, Options{
		Owner: s.Owner, Repo: s.Name, CodeOwner: opt.CodeOwner,
		ChuckAppID: opt.ChuckAppIDs[strings.ToLower(s.Owner)], Chuck: opt.Chuck,
	})
	// A repo that was listed and then cannot be read at all, or whose
	// loop.json could not be read, has no result and no known builder.
	unread := len(rep.Rows) == 0 || rep.Rows[0].Status != Pass || rep.Loop == LoopUnread
	if !unread {
		var root []struct {
			Name string `json:"name"`
		}
		path := "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Name) + "/contents"
		// An empty repo answers 404: it has no files to name.
		if getJSON(ctx, f, path, &root) == nil {
			s.RootFiles = []string{}
			for _, e := range root {
				s.RootFiles = append(s.RootFiles, e.Name)
			}
		}
	}
	if !f.failed && !unread {
		s.Report = rep
	}
	return s
}
