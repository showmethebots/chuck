package powers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// maxManifest bounds a manifest read whole: what the contents API returns
// inline. The engine never fetches a larger one (TooLarge).
const maxManifest = 1 << 20

// manifest compares a dependency or platform file at the PR's base and head.
func (s *scan) manifest(m Manifest) {
	if m.Err != "" {
		s.add(Finding{Kind: KindUnread, What: m.Path, File: m.Path, Note: "chuck could not read it whole"})
		return
	}
	if m.HeadMissing {
		return
	}
	if m.TooLarge || len(m.Base) > maxManifest || len(m.Head) > maxManifest {
		s.add(Finding{Kind: KindUnread, What: m.Path, File: m.Path, Note: "too large to read whole"})
		return
	}
	var ok bool
	switch path.Base(m.Path) {
	case "package.json":
		ok = s.packageJSON(m)
	case "go.mod":
		ok = s.goMod(m)
	case "requirements.txt":
		ok = s.requirements(m)
	case "wrangler.json", "wrangler.jsonc":
		ok = s.wranglerJSON(m)
	default:
		return
	}
	if !ok {
		s.add(Finding{Kind: KindUnread, What: m.Path, File: m.Path, Note: "chuck could not parse it"})
	}
}

var depSections = []struct{ key, note string }{
	{"dependencies", "runtime"}, {"devDependencies", "dev"},
	{"optionalDependencies", "optional"}, {"peerDependencies", "peer"},
}

// installHooks are the npm scripts that run on install.
var installHooks = []string{"preinstall", "install", "postinstall", "prepare"}

// registrySpec is a version range npm resolves from the registry; anything
// else (git, a URL, a file, a tarball) installs code from somewhere else.
var registrySpec = regexp.MustCompile(`^(?:npm:[^\s]+|workspace:.*|[\^~><=| 0-9A-Za-z.*+-]*)$`)

// npmAlias is the package an npm: spec installs.
func npmAlias(spec string) (string, bool) {
	rest, ok := strings.CutPrefix(spec, "npm:")
	if !ok || rest == "" {
		return "", false
	}
	// The version follows the last @ that is not the scope's.
	if i := strings.LastIndex(rest, "@"); i > 0 {
		rest = rest[:i]
	}
	return rest, true
}

type packageFile struct {
	Name    string            `json:"name"`
	Scripts map[string]string `json:"scripts"`
	deps    map[string]string
	section map[string]string
	// pins are overrides (npm, pnpm) and resolutions (yarn) entries, by
	// where they sit and their key, as raw JSON.
	pins map[string]string
}

func parsePackage(b []byte, missing bool) (packageFile, bool) {
	p := packageFile{deps: map[string]string{}, section: map[string]string{}, pins: map[string]string{}}
	if missing {
		return p, true
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return p, false
	}
	_ = json.Unmarshal(raw["name"], &p.Name)
	_ = json.Unmarshal(raw["scripts"], &p.Scripts)
	var pnpm map[string]json.RawMessage
	_ = json.Unmarshal(raw["pnpm"], &pnpm)
	// The browser field can swap a package for a local file when a bundler
	// builds for the browser or a worker: it is a pin too.
	for where, r := range map[string]json.RawMessage{"overrides": raw["overrides"], "resolutions": raw["resolutions"],
		"pnpm.overrides": pnpm["overrides"], "browser": raw["browser"]} {
		if where == "browser" && len(r) > 0 && r[0] == '"' {
			p.pins[where+"\x00main"] = string(r)
			continue
		}
		var pins map[string]json.RawMessage
		if len(r) > 0 && json.Unmarshal(r, &pins) != nil {
			return p, false
		}
		for k, v := range pins {
			p.pins[where+"\x00"+k] = string(v)
		}
	}
	for _, sec := range depSections {
		var d map[string]string
		if r, ok := raw[sec.key]; ok && json.Unmarshal(r, &d) != nil {
			return p, false
		}
		for name, spec := range d {
			if _, ok := p.deps[name]; !ok {
				p.deps[name], p.section[name] = spec, sec.note
			}
		}
	}
	return p, true
}

func (s *scan) packageJSON(m Manifest) bool {
	base, ok1 := parsePackage(m.Base, m.BaseMissing)
	head, ok2 := parsePackage(m.Head, false)
	if !ok1 || !ok2 {
		return false
	}
	for _, name := range sortedKeys(head.deps) {
		spec := head.deps[name]
		old, had := base.deps[name]
		switch {
		case !had:
			note := head.section[name] + " dependency"
			outside := !registrySpec.MatchString(spec)
			if outside {
				note += ", installed from outside the registry"
			}
			s.add(Finding{Kind: KindDependency, What: name, File: m.Path, Note: note, never: outside})
		case spec != old && !registrySpec.MatchString(spec):
			s.add(Finding{Kind: KindDependency, What: name, File: m.Path, Note: "now installed from outside the registry", never: true})
		}
		// An npm: alias installs another package under this name: the
		// package it names is the dependency the charter must allow.
		if target, ok := npmAlias(spec); ok && (!had || spec != old) {
			s.add(Finding{Kind: KindDependency, What: target, File: m.Path, Note: "installed under the name " + shownAs(KindDependency, clip(name, 60))})
		}
	}
	own := head.Name
	if own == "" {
		own = m.Path
	}
	for _, hook := range installHooks {
		if v := head.Scripts[hook]; v != "" && v != base.Scripts[hook] {
			s.add(Finding{Kind: KindInstallScript, What: own, File: m.Path, Note: "its own " + hook + " script runs on install", never: true})
		}
	}
	// Any other script runs when a person or CI runs it: a change is a
	// rule of how the repo builds and tests, so it is named.
	names := map[string]bool{}
	for n := range base.Scripts {
		names[n] = true
	}
	for n := range head.Scripts {
		names[n] = true
	}
	for _, n := range sortedKeys(names) {
		if slices.Contains(installHooks, n) && head.Scripts[n] != "" {
			continue
		}
		b, inBase := base.Scripts[n]
		h, inHead := head.Scripts[n]
		switch {
		case !inBase:
			s.add(Finding{Kind: KindPackageRule, What: n, File: m.Path, Note: "adds a script"})
		case !inHead:
			s.add(Finding{Kind: KindPackageRule, What: n, File: m.Path, Note: "removes a script"})
		case b != h:
			s.add(Finding{Kind: KindPackageRule, What: n, File: m.Path, Note: "changes a script"})
		}
	}
	pins := map[string]bool{}
	for k := range base.pins {
		pins[k] = true
	}
	for k := range head.pins {
		pins[k] = true
	}
	for _, k := range sortedKeys(pins) {
		b, inBase := base.pins[k]
		h, inHead := head.pins[k]
		where, name, _ := strings.Cut(k, "\x00")
		switch {
		case !inHead:
			s.add(Finding{Kind: KindPackageRule, What: name, File: m.Path, Note: "no longer pinned in " + where})
		case !inBase || b != h:
			s.add(Finding{Kind: KindPackageRule, What: name, File: m.Path, Note: "pinned in " + where})
		}
	}
	return true
}

var (
	goRequire = regexp.MustCompile(`^\s*(?:require\s+)?([A-Za-z0-9][^\s]*)\s+v[0-9][^\s]*`)
	goReplace = regexp.MustCompile(`^\s*(?:replace\s+)?([A-Za-z0-9][^\s]*)((?:\s+v[^\s]+)?\s+=>.*)$`)
)

// goModules are a go.mod's required modules and replaced ones.
// goModules are a go.mod's required modules, and its replaced ones with
// what each replace says (its versions and target).
func goModules(b []byte) (req map[string]bool, repl map[string]string) {
	req, repl = map[string]bool{}, map[string]string{}
	block := ""
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), maxManifest)
	for sc.Scan() {
		ln := sc.Text()
		if i := strings.Index(ln, "//"); i >= 0 {
			ln = ln[:i]
		}
		t := strings.TrimSpace(ln)
		switch {
		case t == ")":
			block = ""
			continue
		case strings.HasSuffix(t, "(") && (strings.HasPrefix(t, "require") || strings.HasPrefix(t, "replace")):
			block = strings.Fields(t)[0]
			continue
		}
		inReq := block == "require" || strings.HasPrefix(t, "require ")
		inRepl := block == "replace" || strings.HasPrefix(t, "replace ")
		if m := goReplace.FindStringSubmatch(t); m != nil && inRepl {
			repl[m[1]] += strings.Join(strings.Fields(m[2]), " ") + "\n"
		} else if m := goRequire.FindStringSubmatch(t); m != nil && inReq {
			req[m[1]] = true
		}
	}
	return req, repl
}

func (s *scan) goMod(m Manifest) bool {
	baseReq, baseRepl := goModules(m.Base)
	headReq, headRepl := goModules(m.Head)
	for _, mod := range sortedKeys(headReq) {
		if !baseReq[mod] {
			s.add(Finding{Kind: KindDependency, What: mod, File: m.Path, Note: "Go module"})
		}
	}
	// A replace, new or pointed somewhere else, swaps a module's code: no
	// charter entry grants that.
	for _, mod := range sortedKeys(headRepl) {
		if headRepl[mod] != baseRepl[mod] {
			s.add(Finding{Kind: KindDependency, What: mod, File: m.Path, Note: "replaced with code from elsewhere", never: true})
		}
	}
	return true
}

var pipName = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)`)

// pipPackages are a requirements file's packages, and the lines that
// install from elsewhere (an editable path, a URL, a VCS).
func pipPackages(b []byte) (names, other map[string]bool) {
	names, other = map[string]bool{}, map[string]bool{}
	for _, ln := range strings.Split(string(b), "\n") {
		if i := strings.Index(ln, " #"); i >= 0 {
			ln = ln[:i]
		}
		t := strings.TrimSpace(ln)
		switch {
		case t == "" || strings.HasPrefix(t, "#"):
		case strings.HasPrefix(t, "-r ") || strings.HasPrefix(t, "-c ") || strings.HasPrefix(t, "--hash"):
		case strings.HasPrefix(t, "-") || strings.Contains(t, "://") || strings.Contains(t, " @ "):
			other[t] = true
		default:
			if m := pipName.FindStringSubmatch(t); m != nil {
				names[strings.ToLower(strings.ReplaceAll(m[1], "_", "-"))] = true
			}
		}
	}
	return names, other
}

// pipSource names a requirements line that installs from elsewhere: the
// package it names, else where it comes from (host and path).
func pipSource(line string) string {
	if i := strings.Index(line, " @ "); i > 0 {
		return strings.TrimSpace(line[:i])
	}
	if i := strings.Index(line, "#egg="); i >= 0 {
		if m := pipName.FindStringSubmatch(line[i+len("#egg="):]); m != nil {
			return m[1]
		}
	}
	if i := strings.Index(line, "://"); i >= 0 {
		src := line[i+len("://"):]
		if j := strings.IndexAny(src, "#@ "); j >= 0 {
			src = src[:j]
		}
		return src
	}
	return line
}

func (s *scan) requirements(m Manifest) bool {
	baseNames, baseOther := pipPackages(m.Base)
	headNames, headOther := pipPackages(m.Head)
	for _, n := range sortedKeys(headNames) {
		if !baseNames[n] {
			s.add(Finding{Kind: KindDependency, What: n, File: m.Path, Note: "Python package"})
		}
	}
	for _, o := range sortedKeys(headOther) {
		if !baseOther[o] {
			s.add(Finding{Kind: KindDependency, What: pipSource(o), File: m.Path, Note: "installed from outside the registry", never: true})
		}
	}
	return true
}

// wrangler is what a Workers config grants: bindings, crons and routes,
// and its plain vars.
type wrangler struct {
	bindings, crons, routes, vars map[string]bool
	sendEmail                     bool
}

func parseWrangler(b []byte, missing bool) (wrangler, bool) {
	w := wrangler{bindings: map[string]bool{}, crons: map[string]bool{}, routes: map[string]bool{}, vars: map[string]bool{}}
	if missing {
		return w, true
	}
	var root any
	if json.Unmarshal(stripJSONC(b), &root) != nil {
		return w, false
	}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if key == "vars" {
				for k := range x {
					w.vars[k] = true
				}
				return
			}
			if b, ok := x["binding"].(string); ok {
				w.bindings[b] = true
			}
			if key == "route" {
				if p, ok := x["pattern"].(string); ok {
					w.routes[p] = true
				}
			}
			for k, c := range x {
				walk(k, c)
			}
		case []any:
			for _, c := range x {
				switch key {
				case "crons":
					if s, ok := c.(string); ok {
						w.crons[s] = true
					}
				case "routes":
					switch r := c.(type) {
					case string:
						w.routes[r] = true
					case map[string]any:
						if p, ok := r["pattern"].(string); ok {
							w.routes[p] = true
						}
					}
				case "bindings", "send_email":
					// Durable Objects and email bindings are named by "name".
					if o, ok := c.(map[string]any); ok {
						if n, ok := o["name"].(string); ok {
							w.bindings[n] = true
						}
						if key == "send_email" {
							w.sendEmail = true
						}
					}
				}
				walk(key, c)
			}
		case string:
			if key == "route" {
				w.routes[x] = true
			}
		}
	}
	walk("", root)
	return w, true
}

func (s *scan) wranglerJSON(m Manifest) bool {
	base, ok1 := parseWrangler(m.Base, m.BaseMissing)
	head, ok2 := parseWrangler(m.Head, false)
	if !ok1 || !ok2 {
		return false
	}
	for v := range head.vars {
		s.plainVars[v] = true
	}
	for _, b := range sortedKeys(head.bindings) {
		if !base.bindings[b] {
			s.add(Finding{Kind: KindEnv, What: b, File: m.Path, Note: "new binding"})
		}
	}
	for _, c := range sortedKeys(head.crons) {
		if !base.crons[c] {
			s.add(Finding{Kind: KindTrigger, What: c, File: m.Path, Note: "new cron"})
		}
	}
	for _, r := range sortedKeys(head.routes) {
		if !base.routes[r] {
			s.add(Finding{Kind: KindTrigger, What: r, File: m.Path, Note: "new route"})
		}
	}
	if head.sendEmail && !base.sendEmail {
		s.add(Finding{Kind: KindSend, What: "cloudflare-email", File: m.Path, Note: "new send_email binding"})
	}
	return true
}

// stripJSONC turns JSON with comments and trailing commas into JSON.
func stripJSONC(b []byte) []byte { return dropTrailingCommas(dropComments(b)) }

// dropComments removes // and /* */ comments outside strings.
func dropComments(b []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case inStr:
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i+1 < len(b) && (b[i] != '*' || b[i+1] != '/') {
				i++
			}
			i++
			out = append(out, ' ')
		default:
			out = append(out, c)
		}
	}
	return out
}

// dropTrailingCommas removes a comma followed only by space before } or ].
func dropTrailingCommas(b []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case inStr:
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
		case c == '"':
			inStr = true
		case c == ',':
			j := i + 1
			for j < len(b) && (b[j] == ' ' || b[j] == '\t' || b[j] == '\n' || b[j] == '\r') {
				j++
			}
			if j < len(b) && (b[j] == '}' || b[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
