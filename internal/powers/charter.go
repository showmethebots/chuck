// Package powers is chuck's powers check (#196), run in shadow: for a pull
// request it lists what the change can newly do (call a new host, read a new
// secret, add a dependency, drop data, send or charge, edit the kernel) and
// says whether each is inside the repo's charter, the one-page file of
// powers Clark signs. It decides nothing: the loop never reads its report,
// and the dashboard only shows it.
//
// The package does no I/O (TestPackageImportsNoIO): the engine reads the PR's
// files, the manifests and the charter, and Scan judges them.
package powers

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/showmethebots/chuck/internal/config"
)

// CharterPath is where a repo keeps its charter, on its default branch.
// It is under .claude/, so it is a risk path in every repo and, in a
// chuck-gated one, owned by the person who signs it.
const CharterPath = ".claude/charter.md"

// CharterVersion is the only charter version this package reads.
const CharterVersion = 1

// Caps on a charter, so a long one cannot make a scan slow.
const (
	maxEntries = 200
	maxEntry   = 200
	maxCharter = 256 << 10
)

// Charter is the machine part of a repo's charter: the one ```charter block
// of .claude/charter.md, strict YAML. Everything else in the file is prose
// for people.
type Charter struct {
	Version int `yaml:"version"`
	// Hosts the code may call; "*.example.com" matches its subdomains.
	Hosts []string `yaml:"hosts"`
	// Frames are hosts the app may frame or load through its CSP.
	Frames []string `yaml:"frames"`
	// Env are the secrets and bindings the code may read. Plain config
	// values (wrangler vars) are not powers and need no entry.
	Env []string `yaml:"env"`
	// Scopes are OAuth scopes and permissions it may ask for.
	Scopes []string `yaml:"scopes"`
	// Dependencies it may add; a trailing * matches a prefix.
	Dependencies []string `yaml:"dependencies"`
	// InstallScripts are packages allowed to run install scripts.
	InstallScripts []string `yaml:"install_scripts"`
	// Sends are the providers it may send or charge through.
	Sends []string `yaml:"sends"`
	// Triggers are the crons and routes it may have.
	Triggers []string `yaml:"triggers"`
	// Kernel are extra paths that count as the referee, beyond .claude/**
	// and .github/**.
	Kernel []string `yaml:"kernel"`
	// MinAgeDays is how old a new package must be. Parsed, not yet checked.
	MinAgeDays int `yaml:"min_age_days"`

	kernel []*regexp.Regexp
}

var (
	// fenceOpen opens the charter block: ``` or ~~~ then the info string
	// "charter" and nothing else.
	fenceOpen = regexp.MustCompile("^[ ]{0,3}(```+|~~~+)[ \t]*charter[ \t]*$")
	hostRe    = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	envRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	// pkgRe is a package name as npm, Go and pip write it, with an
	// optional trailing * for a prefix.
	pkgRe = regexp.MustCompile(`^@?[A-Za-z0-9][A-Za-z0-9._/~-]*\*?$|^\*$`)
	// printable is an entry with no control characters.
	printable = regexp.MustCompile(`^[\x20-\x7e]+$`)
)

// ParseCharter reads the charter block out of a charter file and checks it,
// reporting every problem at once.
func ParseCharter(file []byte) (*Charter, error) {
	if len(file) > maxCharter {
		return nil, fmt.Errorf("the charter is %d bytes; at most %d are read", len(file), maxCharter)
	}
	block, err := charterBlock(file)
	if err != nil {
		return nil, err
	}
	if _, err := ReadYAML(block); err != nil {
		return nil, fmt.Errorf("the charter block: %w", err)
	}
	var c Charter
	dec := yaml.NewDecoder(bytes.NewReader(block))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("the charter block: %w", err)
	}
	var errs []error
	if c.Version != CharterVersion {
		errs = append(errs, fmt.Errorf("version is %d; chuck reads version %d", c.Version, CharterVersion))
	}
	check := func(field string, list []string, ok func(string) bool) {
		if len(list) > maxEntries {
			errs = append(errs, fmt.Errorf("%s has %d entries; at most %d", field, len(list), maxEntries))
			return
		}
		for _, s := range list {
			if len(s) > maxEntry || !printable.MatchString(s) || !ok(s) {
				errs = append(errs, fmt.Errorf("%s: %q is not a valid entry", field, clip(s, 80)))
			}
		}
	}
	check("hosts", c.Hosts, hostRe.MatchString)
	check("frames", c.Frames, hostRe.MatchString)
	check("env", c.Env, envRe.MatchString)
	check("scopes", c.Scopes, func(string) bool { return true })
	check("dependencies", c.Dependencies, pkgRe.MatchString)
	check("install_scripts", c.InstallScripts, pkgRe.MatchString)
	check("sends", c.Sends, idRe.MatchString)
	check("triggers", c.Triggers, func(string) bool { return true })
	check("kernel", c.Kernel, func(g string) bool {
		re, err := config.CompileGlob(g)
		if err != nil {
			return false
		}
		c.kernel = append(c.kernel, re)
		return true
	})
	if c.MinAgeDays < 0 || c.MinAgeDays > 365 {
		errs = append(errs, fmt.Errorf("min_age_days is %d; it must be 0 to 365", c.MinAgeDays))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &c, nil
}

// charterBlock is the body of the file's one charter block.
func charterBlock(file []byte) ([]byte, error) {
	lines := strings.Split(strings.ReplaceAll(string(file), "\r\n", "\n"), "\n")
	var body []string
	found, in := 0, false
	var fence string
	for _, ln := range lines {
		if in {
			t := strings.TrimSpace(ln)
			if strings.HasPrefix(t, fence) && strings.Trim(t, fence[:1]) == "" {
				in = false
				continue
			}
			if found == 1 {
				body = append(body, ln)
			}
			continue
		}
		if m := fenceOpen.FindStringSubmatch(ln); m != nil {
			found++
			in, fence = true, m[1]
		}
	}
	switch {
	case found == 0:
		return nil, errors.New("the charter has no ```charter block")
	case found > 1:
		return nil, fmt.Errorf("the charter has %d ```charter blocks; it must have exactly one", found)
	case in:
		return nil, errors.New("the ```charter block is never closed")
	}
	return []byte(strings.Join(body, "\n")), nil
}

// hostIn says whether host is one of list's: the same name, or a subdomain
// of a "*." entry.
func hostIn(list []string, host string) bool {
	for _, h := range list {
		if suffix, ok := strings.CutPrefix(h, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if h == host {
			return true
		}
	}
	return false
}

// pkgIn says whether a package is one of list's: the same name, or one a
// trailing * entry starts.
func pkgIn(list []string, name string) bool {
	for _, p := range list {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if p == name {
			return true
		}
	}
	return false
}

// alwaysKernel are kernel in every repo, as they are risk paths in every
// repo (config's alwaysRisk).
var alwaysKernel = []*regexp.Regexp{mustGlob(".claude/**"), mustGlob(".github/**")}

func mustGlob(g string) *regexp.Regexp {
	re, err := config.CompileGlob(g)
	if err != nil {
		panic(err)
	}
	return re
}

// isKernel says whether path is a kernel file under charter c (nil: no
// charter, so only the paths every repo has).
func isKernel(c *Charter, path string) bool {
	if slices.ContainsFunc(alwaysKernel, func(re *regexp.Regexp) bool { return re.MatchString(path) }) {
		return true
	}
	return c != nil && slices.ContainsFunc(c.kernel, func(re *regexp.Regexp) bool { return re.MatchString(path) })
}

// allows says whether charter c grants finding f.
func (c *Charter) allows(f Finding) bool {
	if c == nil {
		return false
	}
	switch f.Kind {
	case KindHost:
		return hostIn(c.Hosts, f.What)
	case KindFrame:
		return hostIn(c.Frames, f.What)
	case KindEnv:
		return slices.Contains(c.Env, f.What)
	case KindScope:
		return slices.Contains(c.Scopes, f.What)
	case KindDependency:
		return pkgIn(c.Dependencies, f.What)
	case KindInstallScript:
		return pkgIn(c.InstallScripts, f.What)
	case KindSend:
		return slices.Contains(c.Sends, f.What)
	case KindTrigger:
		return slices.Contains(c.Triggers, f.What)
	}
	// A destructive migration, a kernel edit or something chuck could not
	// read is never inside a charter.
	return false
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
