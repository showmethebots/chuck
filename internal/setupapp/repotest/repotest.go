// Package repotest is a fake of the parts of GitHub that setting up a repo
// reads and writes, for tests of the dashboard's Apply, `chuck repo add` and
// `chuck repo new`.
package repotest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Commit is a commit of a Repo.
type Commit struct {
	Tree    string
	Parents []string
	Message string
}

// Repo is acme/app as far as an apply reads and writes it. It serves the
// paths under /repos/acme/app, and acme's merge-gate property.
type Repo struct {
	mu sync.Mutex
	// Missing is a repo GitHub does not show. One that is there but has no
	// Commits is empty.
	Missing bool
	// Visibility is private or public.
	Visibility string
	// GateValues is what acme's merge-gate property allows; nil is an org
	// without the property.
	GateValues []string
	Labels     map[string]int64
	AutoMerge  bool
	// NoAutoMerge is a plan on which GitHub ignores the setting.
	NoAutoMerge bool
	Gate        string
	// Trees is each tree's files, by its sha.
	Trees   map[string]map[string]string
	Commits map[string]Commit
	Refs    map[string]string
	// Pulls is the open pull requests' addresses.
	Pulls []string
	// opened counts every pull request, merged ones too.
	opened int
	// Writes records each write as "token METHOD path".
	Writes []string
	// Fail refuses a write by "METHOD path".
	Fail map[string]int
}

// New is a repo with a README, a CODEOWNERS and nothing of chuck's.
func New() *Repo {
	f := Empty()
	f.Push("main", map[string]string{"README.md": "hi\n", ".github/CODEOWNERS": "* @someone\n"})
	return f
}

// Empty is a private repo with no commit.
func Empty() *Repo {
	return &Repo{
		Visibility: "private", GateValues: []string{"owner", "chuck"},
		Labels: map[string]int64{"bug": 1}, Trees: map[string]map[string]string{},
		Commits: map[string]Commit{}, Refs: map[string]string{}, Fail: map[string]int{},
	}
}

func sha(v any) string {
	b, _ := json.Marshal(v)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:20])
}

func (f *Repo) addTree(files map[string]string) string {
	id := sha(files)
	f.Trees[id] = files
	return id
}

// Push commits files, and only them, to branch.
func (f *Repo) Push(branch string, files map[string]string) {
	tree := f.addTree(files)
	var parents []string
	if head := f.Refs[branch]; head != "" {
		parents = []string{head}
	}
	id := sha([]any{tree, parents, len(f.Commits)})
	f.Commits[id] = Commit{tree, parents, "Update files"}
	f.Refs[branch] = id
}

// Files is what branch holds.
func (f *Repo) Files(branch string) map[string]string {
	return f.Trees[f.Commits[f.Refs[branch]].Tree]
}

// Merge merges the open pull request from branch into main.
func (f *Repo) Merge(branch string) {
	f.Push("main", f.Files(branch))
	delete(f.Refs, branch)
	f.Pulls = nil
}

// contents answers the contents API for path on main: a file, a directory's
// entries, or false when there is neither.
func (f *Repo) contents(path string) (any, bool) {
	files := f.Files("main")
	if content, ok := files[path]; ok {
		return map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))}, true
	}
	kinds := map[string]string{}
	for p := range files {
		if path != "" {
			var under bool
			if p, under = strings.CutPrefix(p, path+"/"); !under {
				continue
			}
		}
		name, _, dir := strings.Cut(p, "/")
		kinds[name] = "file"
		if dir {
			kinds[name] = "dir"
		}
	}
	out := []map[string]string{}
	for _, n := range slices.Sorted(maps.Keys(kinds)) {
		out = append(out, map[string]string{"name": n, "type": kinds[n]})
	}
	return out, len(out) > 0
}

func (f *Repo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	refuse := func(status int) {
		w.WriteHeader(status)
		reply(map[string]string{"message": "refused by the fake"})
	}
	if r.URL.Path == "/orgs/acme/properties/schema/merge-gate" && f.GateValues != nil {
		reply(map[string]any{"value_type": "single_select", "allowed_values": f.GateValues})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/app")
	if !ok || f.Missing {
		refuse(http.StatusNotFound)
		return
	}
	var in struct {
		Name       string `json:"name"`
		AllowMerge bool   `json:"allow_auto_merge"`
		Properties []struct {
			Value string `json:"value"`
		} `json:"properties"`
		BaseTree string `json:"base_tree"`
		Tree     any    `json:"tree"`
		Parents  []string
		Ref, SHA string
		Force    bool
		Head     string
		Message  string
	}
	if r.Method != http.MethodGet {
		f.Writes = append(f.Writes, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" "+r.Method+" "+path)
		if status := f.Fail[r.Method+" "+path]; status != 0 {
			refuse(status)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case r.Method == http.MethodGet && path == "":
		reply(map[string]any{"default_branch": "main", "allow_auto_merge": f.AutoMerge, "visibility": f.Visibility, "owner": map[string]string{"type": "Organization"}})
	case r.Method == http.MethodPatch && path == "":
		f.AutoMerge = in.AllowMerge && !f.NoAutoMerge
		reply(map[string]any{"allow_auto_merge": f.AutoMerge})
	case r.Method == http.MethodGet && path == "/commits":
		if len(f.Commits) == 0 {
			refuse(http.StatusConflict)
			return
		}
		reply([]map[string]string{{"sha": f.Refs["main"]}})
	case r.Method == http.MethodGet && path == "/properties/values":
		out := []map[string]string{}
		if f.Gate != "" {
			out = append(out, map[string]string{"property_name": "merge-gate", "value": f.Gate})
		}
		reply(out)
	case r.Method == http.MethodPatch && path == "/properties/values":
		f.Gate = in.Properties[0].Value
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/labels":
		out := []map[string]any{}
		for _, n := range slices.Sorted(maps.Keys(f.Labels)) {
			out = append(out, map[string]any{"name": n, "id": f.Labels[n]})
		}
		reply(out)
	case r.Method == http.MethodPost && path == "/labels":
		f.Labels[in.Name] = int64(100 + len(f.Labels))
		w.WriteHeader(http.StatusCreated)
		reply(map[string]any{"name": in.Name, "id": f.Labels[in.Name]})
	case r.Method == http.MethodGet && (path == "/contents" || strings.HasPrefix(path, "/contents/")):
		out, ok := f.contents(strings.TrimPrefix(strings.TrimPrefix(path, "/contents"), "/"))
		if !ok {
			refuse(http.StatusNotFound)
			return
		}
		reply(out)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/ref/heads/"):
		id, ok := f.Refs[strings.TrimPrefix(path, "/git/ref/heads/")]
		if !ok {
			refuse(http.StatusNotFound)
			return
		}
		reply(map[string]any{"object": map[string]string{"sha": id}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/git/commits/"):
		c := f.Commits[strings.TrimPrefix(path, "/git/commits/")]
		reply(map[string]any{"message": c.Message, "tree": map[string]string{"sha": c.Tree}})
	case r.Method == http.MethodPost && path == "/git/trees":
		files := maps.Clone(f.Trees[in.BaseTree])
		for _, e := range in.Tree.([]any) {
			m := e.(map[string]any)
			files[m["path"].(string)] = m["content"].(string)
		}
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"sha": f.addTree(files)})
	case r.Method == http.MethodPost && path == "/git/commits":
		c := Commit{in.Tree.(string), in.Parents, in.Message}
		id := sha([]any{c.Tree, c.Parents, len(f.Commits)})
		f.Commits[id] = c
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"sha": id})
	case r.Method == http.MethodPost && path == "/git/refs":
		f.Refs[strings.TrimPrefix(in.Ref, "refs/heads/")] = in.SHA
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/git/refs/heads/"):
		branch := strings.TrimPrefix(path, "/git/refs/heads/")
		if in.Force || !slices.Contains(f.Commits[in.SHA].Parents, f.Refs[branch]) {
			refuse(http.StatusUnprocessableEntity)
			return
		}
		f.Refs[branch] = in.SHA
		reply(map[string]string{})
	case r.Method == http.MethodGet && path == "/pulls":
		out := []map[string]string{}
		if r.URL.Query().Get("head") == "acme:chuck-setup" {
			for _, u := range f.Pulls {
				out = append(out, map[string]string{"html_url": u})
			}
		}
		reply(out)
	case r.Method == http.MethodPost && path == "/pulls":
		f.opened++
		u := fmt.Sprintf("https://github.com/acme/app/pull/%d", f.opened)
		f.Pulls = append(f.Pulls, u)
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"html_url": u})
	default:
		refuse(http.StatusNotFound)
	}
}
