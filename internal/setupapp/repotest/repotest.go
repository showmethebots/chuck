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
	"io"
	"maps"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Commit is a commit of a Repo.
type Commit struct {
	Tree    string
	Parents []string
	Message string
	// Author is set on a commit that was pushed.
	Author string
}

// Repo is acme/app as far as an apply reads and writes it. It serves the
// paths under /repos/acme/app, what creating it takes, and git's own protocol
// for its first push.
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
	// DefaultBranch is main unless a test says otherwise.
	DefaultBranch string
	// GitDir is an empty directory for the first push, which is served by
	// git itself.
	GitDir string
	// Static is a body for each other GET, by path and query.
	Static    map[string]string
	Labels    map[string]int64
	AutoMerge bool
	// NoAutoMerge is a plan on which GitHub ignores the setting.
	NoAutoMerge bool
	Gate        string
	// StuckGate is what holds the first push whatever Gate says.
	StuckGate string
	// FailGate is a merge-gate value that cannot be set.
	FailGate string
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
		Visibility: "private", DefaultBranch: "main", GateValues: []string{"owner", "chuck"},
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
	f.Commits[id] = Commit{Tree: tree, Parents: parents, Message: "Update files"}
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
		out = append(out, map[string]string{"name": n, "path": strings.TrimPrefix(path+"/"+n, "/"), "type": kinds[n]})
	}
	return out, len(out) > 0
}

func (f *Repo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if strings.HasPrefix(r.URL.Path, "/acme/app.git/") {
		f.git(w, r)
		return
	}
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
	if body, ok := f.Static[r.URL.RequestURI()]; ok && r.Method == http.MethodGet {
		_, _ = io.WriteString(w, body)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /user":
		reply(map[string]any{"id": 5, "login": token})
		return
	case "POST /orgs/acme/repos":
		var in struct {
			Name    string
			Private bool
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.Writes = append(f.Writes, token+" POST /orgs/acme/repos")
		if status := f.Fail["POST /orgs/acme/repos"]; status != 0 || !f.Missing || in.Name != "app" {
			w.WriteHeader(max(status, http.StatusUnprocessableEntity))
			reply(map[string]any{"message": "Repository creation failed.", "errors": []map[string]string{{"message": "refused by the fake"}}})
			return
		}
		f.Missing, f.Visibility, f.Gate = false, "public", "owner"
		if in.Private {
			f.Visibility = "private"
		}
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"name": in.Name, "visibility": f.Visibility})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/acme/app")
	if !ok || f.Missing {
		refuse(http.StatusNotFound)
		return
	}
	var in struct {
		Name       string `json:"name"`
		AllowMerge *bool  `json:"allow_auto_merge"`
		Default    string `json:"default_branch"`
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
		f.Writes = append(f.Writes, token+" "+r.Method+" "+path)
		if status := f.Fail[r.Method+" "+path]; status != 0 {
			refuse(status)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case r.Method == http.MethodGet && path == "":
		reply(map[string]any{"default_branch": f.DefaultBranch, "allow_auto_merge": f.AutoMerge, "visibility": f.Visibility, "owner": map[string]string{"type": "Organization"}})
	case r.Method == http.MethodPatch && path == "":
		if in.AllowMerge != nil {
			f.AutoMerge = *in.AllowMerge && !f.NoAutoMerge
		}
		if in.Default != "" {
			f.DefaultBranch = in.Default
		}
		reply(map[string]any{"allow_auto_merge": f.AutoMerge, "default_branch": f.DefaultBranch})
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
		if f.FailGate != "" && in.Properties[0].Value == f.FailGate {
			refuse(http.StatusForbidden)
			return
		}
		f.Gate = in.Properties[0].Value
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/labels":
		out := []map[string]any{}
		for _, n := range slices.Sorted(maps.Keys(f.Labels)) {
			out = append(out, map[string]any{"name": n, "id": f.Labels[n]})
		}
		reply(out)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/labels/"):
		name := strings.TrimPrefix(path, "/labels/")
		if f.Labels[name] == 0 {
			refuse(http.StatusNotFound)
			return
		}
		reply(map[string]any{"name": name, "id": f.Labels[name]})
	case r.Method == http.MethodPost && path == "/labels" && f.Labels[in.Name] != 0:
		refuse(http.StatusUnprocessableEntity)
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
		c := Commit{Tree: in.Tree.(string), Parents: in.Parents, Message: in.Message}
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

// git serves a push with git's own server, and takes in what it accepted.
// As GitHub does, it refuses a push that creates a branch under chuck's gate,
// whose required checks no such commit has.
func (f *Repo) git(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) { http.Error(w, "repotest: "+err.Error(), http.StatusInternalServerError) }
	user, token, _ := r.BasicAuth()
	if user != "x-access-token" || token == "" || f.Missing {
		http.Error(w, "Repository not found.", http.StatusNotFound)
		return
	}
	dir := filepath.Join(f.GitDir, "acme", "app.git")
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"--git-dir", dir}, args...)...).Output()
		return string(out), err
	}
	if _, err := os.Stat(dir); err != nil {
		if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
			fail(fmt.Errorf("%w: %s", err, out))
			return
		}
		for _, kv := range [][2]string{{"http.receivepack", "true"}, {"receive.fsckObjects", "true"}} {
			if _, err := git("config", kv[0], kv[1]); err != nil {
				fail(err)
				return
			}
		}
	}
	hook := "#!/bin/sh\nexit 0\n"
	if f.Gate == "chuck" || f.StuckGate == "chuck" {
		hook = "#!/bin/sh\necho 'error: GH013: Repository rule violations found for refs/heads/main.' >&2\necho '- 2 of 2 required status checks are expected.' >&2\nexit 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		fail(err)
		return
	}
	if r.Method == http.MethodPost {
		f.Writes = append(f.Writes, token+" push")
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		fail(err)
		return
	}
	(&cgi.Handler{Path: bin, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + f.GitDir, "GIT_HTTP_EXPORT_ALL=1"}}).ServeHTTP(w, r)

	log, err := git("log", "--format=%H%n%P%n%an <%ae>%n%s", "main", "--")
	if err != nil {
		return // Nothing was pushed.
	}
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) != 4 {
		fail(fmt.Errorf("more than one commit: %q", lines))
		return
	}
	names, err := git("ls-tree", "-r", "-z", "--name-only", "main")
	if err != nil {
		fail(err)
		return
	}
	files := map[string]string{}
	for _, name := range strings.Split(strings.TrimSuffix(names, "\x00"), "\x00") {
		if files[name], err = git("show", "main:"+name); err != nil {
			fail(err)
			return
		}
	}
	f.Commits[lines[0]] = Commit{Tree: f.addTree(files), Parents: strings.Fields(lines[1]), Author: lines[2], Message: lines[3]}
	f.Refs["main"] = lines[0]
}
