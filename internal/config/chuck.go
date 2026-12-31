package config

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ChuckFile is chuck-wide config's name inside the config directory.
const ChuckFile = "chuck.yaml"

// Chuck is config/chuck.yaml. String fields may hold ${VAR} references,
// which stay unresolved until Resolve (ResolveSetupApp for setup_app):
// `chuck validate` checks the file in
// CI, where none of the secrets exist.
type Chuck struct {
	Humans   []Human   `yaml:"humans"`
	Apps     []App     `yaml:"apps"`
	Builders []Builder `yaml:"builders"`
	// IssueAuthors are the bot users, besides humans, whose issues the
	// dashboard's Approve all may approve with an approach (#113): chuck's
	// own App, which opens the sub-issues intake splits off, and any other
	// bot trusted to write work. A builder's bot never is.
	IssueAuthors     []int64  `yaml:"issue_authors"`
	Workers          Workers  `yaml:"workers"`
	Spend            Spend    `yaml:"spend"`
	Tick             Duration `yaml:"tick"`
	WebhookRetention Duration `yaml:"webhook_retention"`
	// SetupApp is nil when chuck.yaml has no setup_app section, and on
	// Resolve's copy. ResolveSetupApp says whether the App is configured.
	SetupApp *SetupApp `yaml:"setup_app"`
	// CodeOwner is the GitHub login or org/team every repo's CODEOWNERS
	// must name: what a repo's setup writes (#115) and what `chuck repo
	// doctor` checks unless --code-owner says otherwise (#167). Required.
	CodeOwner string `yaml:"code_owner"`
	// Warden is the model that reviews kernel changes, in shadow (#200).
	// Nil leaves the warden with its rules in code alone.
	Warden *Warden `yaml:"warden"`
}

var codeOwnerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}(/[A-Za-z0-9_.-]+)?$`)

const wantCodeOwner = "want a GitHub login or org/team without the at sign"

// bareAtRe finds a code_owner typed with its @ and no quotes. That is not
// YAML, and the decoder's error names only a line.
var bareAtRe = regexp.MustCompile(`(?m)^code_owner:[ \t]*@`)

// Human is a GitHub user chuck trusts: dashboard login, labels that start
// or approve stages and merges. The numeric id is the
// identity; logins can be renamed and reused.
type Human struct {
	ID int64 `yaml:"id"`
}

// App is one GitHub App chuck acts as. AppID is a string so it can be a
// ${VAR}; it must resolve to a positive integer.
type App struct {
	Owner             string `yaml:"owner"`
	AppID             string `yaml:"app_id"`
	PrivateKey        string `yaml:"private_key"`
	OAuthClientID     string `yaml:"oauth_client_id"`
	OAuthClientSecret string `yaml:"oauth_client_secret"`
}

// Builder is a builder App: one that writes code and opens pull requests
// on its own branches, which chuck then reviews and delivers (#73). chuck
// never pushes to a builder's branch.
type Builder struct {
	// Name is how loop.json and the builder:<name> label refer to it.
	Name string `yaml:"name"`
	// AppID is the builder's GitHub App id.
	AppID int64 `yaml:"app_id"`
	// BotID is the numeric id of the App's bot user ("<slug>[bot]"): the
	// author GitHub puts on the builder's pull requests and events, so it
	// is what a ready-for-review is trusted by.
	BotID int64 `yaml:"bot_id"`
	// BranchPrefix is where the builder's branches live, ending in "/".
	BranchPrefix string `yaml:"branch_prefix"`
	// SelfStart lets the builder open a PR for an issue chuck never
	// assigned it (#89): the PR's "Closes #N" on an open issue with no loop
	// item puts the issue in in-pr and the PR in review, skipping the
	// awaiting-approval gate. That gate is skipped, so set it only for a
	// builder whose App key is out of everyone else's reach (for Claude,
	// the key never leaves Clark's own machine). A shared App, or one whose
	// key anyone else can use, must not have it.
	SelfStart bool `yaml:"self_start"`
}

// Workers says where stage workers run.
type Workers struct {
	FlyApp           string   `yaml:"fly_app"`
	Image            string   `yaml:"image"`
	WallClockCeiling Duration `yaml:"wall_clock_ceiling"`
}

// Spend caps Claude spend per calendar month, in US dollars.
type Spend struct {
	MonthlyUSD        float64 `yaml:"monthly_usd"`
	PerRepoMonthlyUSD float64 `yaml:"per_repo_monthly_usd"`
	// Prices is what the Claude proxy charges a run, by model. A launch
	// on a model with no price escalates, so the caps above never count
	// an unpriced run as free.
	Prices map[string]Price `yaml:"prices"`
}

// Warden is the warden's reviewer: an OpenAI model, since every builder
// and chuck's own reviewer run on Claude. Its key is OPENAI_API_KEY in the
// environment, never here, and without one it is off.
type Warden struct {
	Model  string `yaml:"model"`
	Effort string `yaml:"effort"`
	// MonthlyUSD caps it apart from spend.monthly_usd, which is Claude's.
	MonthlyUSD float64 `yaml:"monthly_usd"`
	Price      Price   `yaml:"price"`
}

// WardenEfforts are the reasoning efforts the warden may ask for.
var WardenEfforts = []string{"low", "medium", "high", "xhigh", "max"}

func (w *Warden) validate(p *problems) {
	if strings.TrimSpace(w.Model) == "" || hasRef(w.Model) {
		p.add("warden.model: required, a model name")
	}
	if strings.HasPrefix(strings.ToLower(w.Model), "claude") {
		p.add("warden.model: %q is of the family that writes the changes; the warden must be of another", w.Model)
	}
	if !slices.Contains(WardenEfforts, w.Effort) {
		p.add("warden.effort: want one of %s, got %q", strings.Join(WardenEfforts, ", "), w.Effort)
	}
	if !(w.MonthlyUSD > 0) || math.IsInf(w.MonthlyUSD, 1) { // also NaN
		p.add("warden.monthly_usd: required, above zero; there is no unlimited")
	}
	w.Price.validate(p, "warden.price")
}

// Price is a model's price in US dollars per million tokens.
type Price struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheWrite float64 `yaml:"cache_write"`
	CacheRead  float64 `yaml:"cache_read"`
}

func (pr Price) validate(p *problems, at string) {
	for _, f := range []struct {
		name string
		v    float64
	}{{"input", pr.Input}, {"output", pr.Output}, {"cache_write", pr.CacheWrite}, {"cache_read", pr.CacheRead}} {
		if !(f.v >= 0) || math.IsInf(f.v, 1) { // also NaN
			p.add("%s.%s: want a finite price, zero or above", at, f.name)
		}
	}
	if !(pr.Input > 0) || !(pr.Output > 0) {
		p.add("%s: input and output are required, above zero", at)
	}
}

// USD is what usage costs at p.
func (p Price) USD(input, output, cacheWrite, cacheRead int64) float64 {
	return (float64(input)*p.Input + float64(output)*p.Output +
		float64(cacheWrite)*p.CacheWrite + float64(cacheRead)*p.CacheRead) / 1e6
}

// Dearest is the highest listed price of each kind, for usage on a model
// with no price of its own; false when nothing is listed.
func (s Spend) Dearest() (Price, bool) {
	var d Price
	for _, p := range s.Prices {
		d.Input, d.Output = max(d.Input, p.Input), max(d.Output, p.Output)
		d.CacheWrite, d.CacheRead = max(d.CacheWrite, p.CacheWrite), max(d.CacheRead, p.CacheRead)
	}
	return d, len(s.Prices) > 0
}

// PriceFor is the price of model, matched exactly or, for a dated model
// id such as claude-x-1-20250101, by the longest listed prefix followed
// by "-".
func (s Spend) PriceFor(model string) (Price, bool) {
	if p, ok := s.Prices[model]; ok {
		return p, true
	}
	best, found := "", false
	for k := range s.Prices {
		if k != "" && strings.HasPrefix(model, k+"-") && len(k) > len(best) {
			best, found = k, true
		}
	}
	return s.Prices[best], found
}

// IsHuman reports whether id is in humans.
func (c *Chuck) IsHuman(id int64) bool {
	for _, h := range c.Humans {
		if h.ID == id {
			return true
		}
	}
	return false
}

// LoadChuck reads and checks dir/chuck.yaml without resolving references.
func LoadChuck(dir string) (*Chuck, error) {
	b, err := os.ReadFile(filepath.Join(dir, ChuckFile))
	if err != nil {
		return nil, err
	}
	return ParseChuck(b)
}

// ParseChuck decodes chuck.yaml strictly and reports every structural
// problem at once. References are checked for syntax, not resolved.
func ParseChuck(b []byte) (*Chuck, error) {
	var c Chuck
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if bareAtRe.Match(b) {
			err = fmt.Errorf("%w\ncode_owner: "+wantCodeOwner, err)
		}
		return nil, fmt.Errorf("%s: %w", ChuckFile, err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Chuck) validate() error {
	var p problems
	if len(c.Humans) == 0 {
		p.add("humans: at least one is required")
	}
	seenHuman := map[int64]bool{}
	for i, h := range c.Humans {
		if h.ID <= 0 {
			p.add("humans[%d].id: want a GitHub numeric user id, got %d", i, h.ID)
		}
		if seenHuman[h.ID] {
			p.add("humans[%d].id: %d is listed twice", i, h.ID)
		}
		seenHuman[h.ID] = true
	}

	if len(c.Apps) == 0 {
		p.add("apps: at least one is required")
	}
	seenOwner := map[string]bool{}
	for i, a := range c.Apps {
		at := fmt.Sprintf("apps[%d]", i)
		if a.Owner == "" {
			p.add("%s.owner: required", at)
		}
		if seenOwner[a.Owner] {
			p.add("%s.owner: %q is listed twice", at, a.Owner)
		}
		seenOwner[a.Owner] = true
		checkValue(&p, at+".app_id", a.AppID, false)
		if a.AppID != "" && !hasRef(a.AppID) {
			checkAppID(&p, at+".app_id", a.AppID)
		}
		checkValue(&p, at+".oauth_client_id", a.OAuthClientID, false)
		// A secret written into the file would be committed and baked into
		// the image, so these two may only name an environment variable.
		checkValue(&p, at+".private_key", a.PrivateKey, true)
		checkValue(&p, at+".oauth_client_secret", a.OAuthClientSecret, true)
	}

	switch {
	case c.CodeOwner == "":
		p.add("code_owner: required, the GitHub login or org/team every repo's CODEOWNERS must name")
	case !codeOwnerRe.MatchString(c.CodeOwner):
		p.add("code_owner: "+wantCodeOwner+", got %q", c.CodeOwner)
	}
	c.validateBuilders(&p, seenHuman)
	c.validateIssueAuthors(&p, seenHuman)
	if c.SetupApp != nil {
		c.SetupApp.validate(&p)
	}

	checkValue(&p, "workers.fly_app", c.Workers.FlyApp, false)
	checkValue(&p, "workers.image", c.Workers.Image, false)
	if c.Workers.WallClockCeiling <= 0 {
		p.add("workers.wall_clock_ceiling: required, above zero")
	}

	if !(c.Spend.MonthlyUSD > 0) || math.IsInf(c.Spend.MonthlyUSD, 1) { // also NaN
		p.add("spend.monthly_usd: required, above zero; there is no unlimited")
	}
	if !(c.Spend.PerRepoMonthlyUSD > 0) || math.IsInf(c.Spend.PerRepoMonthlyUSD, 1) {
		p.add("spend.per_repo_monthly_usd: required, above zero; there is no unlimited")
	}
	if c.Spend.PerRepoMonthlyUSD > c.Spend.MonthlyUSD && c.Spend.MonthlyUSD > 0 {
		p.add("spend.per_repo_monthly_usd: %v is above spend.monthly_usd %v", c.Spend.PerRepoMonthlyUSD, c.Spend.MonthlyUSD)
	}
	for _, model := range slices.Sorted(maps.Keys(c.Spend.Prices)) {
		pr, at := c.Spend.Prices[model], "spend.prices."+model
		if strings.TrimSpace(model) == "" {
			p.add("spend.prices: a model name is empty")
		}
		pr.validate(&p, at)
	}
	if c.Warden != nil {
		c.Warden.validate(&p)
	}
	if c.Tick < Duration(time.Minute) {
		p.add("tick: required, at least 1m")
	}
	if c.WebhookRetention < Duration(24*time.Hour) {
		p.add("webhook_retention: required, at least 24h")
	}
	return p.err()
}

// MaxBuilders caps builders in chuck.yaml and in a loop.json; the
// schema's maxItems agrees.
const MaxBuilders = 20

// builderNameRe is a builder's name. It is the tail of the builder:<name>
// label, and GitHub caps a label at 50 characters. The schema's pattern
// matches it.
var builderNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// validateIssueAuthors checks issue_authors: positive ids listed once,
// none a human (they are already trusted) and none a builder's bot, whose
// issues the minions service files from a model's words.
func (c *Chuck) validateIssueAuthors(p *problems, humans map[int64]bool) {
	builders := map[int64]bool{}
	for _, b := range c.Builders {
		builders[b.BotID] = true
	}
	seen := map[int64]bool{}
	for i, id := range c.IssueAuthors {
		at := fmt.Sprintf("issue_authors[%d]", i)
		switch {
		case id <= 0:
			p.add("%s: want the numeric id of a bot user, got %d", at, id)
		case seen[id]:
			p.add("%s: %d is listed twice", at, id)
		case humans[id]:
			p.add("%s: %d is in humans already", at, id)
		case builders[id]:
			p.add("%s: %d is a builder's bot; a builder's issues are never approved in a batch", at, id)
		}
		seen[id] = true
	}
}

// validateBuilders checks builders: every id is a positive number, no
// bot is also a human (a builder's comment must never count as a
// person's), and every branch prefix is a branch path ending in "/" that
// overlaps no other builder's, so a branch names at most one writer. One
// App may carry several builders (the minions share smtb-builder): the
// branch prefix tells them apart, so an App listed twice must name the
// same bot user each time, and none of its builders may self_start, since
// its key reaches more than one builder.
func (c *Chuck) validateBuilders(p *problems, humans map[int64]bool) {
	if len(c.Builders) > MaxBuilders {
		p.add("builders: at most %d, got %d", MaxBuilders, len(c.Builders))
	}
	names := map[string]bool{}
	botOf, appOf, uses := map[int64]int64{}, map[int64]int64{}, map[int64]int{}
	for _, b := range c.Builders {
		if b.AppID > 0 {
			uses[b.AppID]++
		}
	}
	for i, b := range c.Builders {
		at := fmt.Sprintf("builders[%d]", i)
		if !builderNameRe.MatchString(b.Name) {
			p.add("%s.name: want lowercase letters, digits and \"-\", starting with a letter, at most 40, got %q", at, b.Name)
		} else if names[b.Name] {
			p.add("%s.name: %q is listed twice", at, b.Name)
		}
		names[b.Name] = true
		if b.AppID <= 0 {
			p.add("%s.app_id: want a GitHub App id, got %d", at, b.AppID)
		} else if bot, seen := botOf[b.AppID]; seen && bot != b.BotID {
			p.add("%s.app_id: %d is listed before with bot_id %d; an App has one bot user", at, b.AppID, bot)
		}
		switch {
		case b.BotID <= 0:
			p.add("%s.bot_id: want the numeric id of the App's bot user, got %d", at, b.BotID)
		case humans[b.BotID]:
			p.add("%s.bot_id: %d is also in humans; a builder is never a person", at, b.BotID)
		default:
			if app, seen := appOf[b.BotID]; seen && app != b.AppID {
				p.add("%s.bot_id: %d is listed before with app_id %d; a bot user belongs to one App", at, b.BotID, app)
			}
		}
		if b.AppID > 0 {
			if _, seen := botOf[b.AppID]; !seen {
				botOf[b.AppID] = b.BotID
			}
		}
		if b.BotID > 0 {
			if _, seen := appOf[b.BotID]; !seen {
				appOf[b.BotID] = b.AppID
			}
		}
		if b.SelfStart && uses[b.AppID] > 1 {
			p.add("%s.self_start: App %d carries more than one builder, so its key reaches more than one; a shared App never self-starts", at, b.AppID)
		}
		if !validBranchPrefix(b.BranchPrefix) {
			p.add("%s.branch_prefix: want a branch path ending in \"/\", like \"tinker/\", got %q", at, b.BranchPrefix)
			continue
		}
		for j, o := range c.Builders[:i] {
			if validBranchPrefix(o.BranchPrefix) && overlaps(b.BranchPrefix, o.BranchPrefix) {
				p.add("%s.branch_prefix: %q overlaps builders[%d]'s %q", at, b.BranchPrefix, j, o.BranchPrefix)
			}
		}
	}
}

func validBranchPrefix(s string) bool {
	if !strings.HasSuffix(s, "/") || len(s) < 2 || !branchRe.MatchString(s) {
		return false
	}
	for _, part := range strings.Split(strings.TrimSuffix(s, "/"), "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return !strings.Contains(s, "..")
}

// overlaps reports whether either prefix is a prefix of the other, so some
// branch would sit under both.
func overlaps(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// Builder returns the builder named name.
func (c *Chuck) Builder(name string) (Builder, bool) {
	for _, b := range c.Builders {
		if b.Name == name {
			return b, true
		}
	}
	return Builder{}, false
}

// CheckLoop checks what a repo's loop.json says against chuck.yaml: every
// builder it names must be one listed here. A repo that fails is invalid
// and launches nothing, like one whose loop.json does not parse.
func (c *Chuck) CheckLoop(l *Loop) error {
	var p problems
	for i, name := range l.Builders {
		if _, ok := c.Builder(name); !ok {
			p.add("builders[%d]: %q is not a builder in config/chuck.yaml", i, name)
		}
	}
	return p.err()
}

var (
	refRe      = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*)\}`)
	wholeRefRe = regexp.MustCompile(`^\$\{[A-Z][A-Z0-9_]*\}$`)
)

func hasRef(s string) bool { return refRe.MatchString(s) }

// checkValue requires a value, rejects a "$" that is not part of a valid
// ${VAR} (a typo there would otherwise be used literally), and when
// refOnly, requires the whole value to be one reference.
func checkValue(p *problems, at, v string, refOnly bool) {
	if v == "" {
		p.add("%s: required", at)
		return
	}
	if strings.Contains(refRe.ReplaceAllString(v, ""), "$") {
		p.add("%s: %q has a \"$\" that is not a ${VAR} reference", at, v)
	}
	if refOnly && !wholeRefRe.MatchString(v) {
		p.add("%s: must be a ${VAR} reference to an environment variable, never the value itself", at)
	}
}

func checkAppID(p *problems, at, v string) {
	if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
		p.add("%s: want a positive integer, got %q", at, v)
	}
}

// Resolve returns a copy of c with every ${VAR} replaced from getenv. An
// unset or empty variable is an error, and every one is reported. The
// resolved values are checked too: app_id is a positive integer and
// private_key is a PEM private key. setup_app is left out: the copy's
// SetupApp is nil (see ResolveSetupApp).
func (c *Chuck) Resolve(getenv func(string) string) (*Chuck, error) {
	var p problems
	sub := func(at, v string) string {
		return refRe.ReplaceAllStringFunc(v, func(ref string) string {
			name := refRe.FindStringSubmatch(ref)[1]
			val := getenv(name)
			if val == "" {
				p.add("%s: environment variable %s is not set", at, name)
			}
			return val
		})
	}
	r := *c
	r.Apps = make([]App, len(c.Apps))
	for i, a := range c.Apps {
		at := fmt.Sprintf("apps[%d]", i)
		r.Apps[i] = App{
			Owner:             sub(at+".owner", a.Owner),
			AppID:             sub(at+".app_id", a.AppID),
			PrivateKey:        sub(at+".private_key", a.PrivateKey),
			OAuthClientID:     sub(at+".oauth_client_id", a.OAuthClientID),
			OAuthClientSecret: sub(at+".oauth_client_secret", a.OAuthClientSecret),
		}
		if r.Apps[i].AppID != "" {
			checkAppID(&p, at+".app_id", r.Apps[i].AppID)
		}
		if r.Apps[i].PrivateKey != "" && !isPrivateKey(r.Apps[i].PrivateKey) {
			// Never quote the value: it is a secret.
			p.add("%s.private_key: not a PEM-encoded private key", at)
		}
	}
	r.Humans = append([]Human(nil), c.Humans...)
	r.Builders = append([]Builder(nil), c.Builders...)
	r.IssueAuthors = append([]int64(nil), c.IssueAuthors...)
	r.SetupApp = nil // resolved only by ResolveSetupApp
	r.Workers.FlyApp = sub("workers.fly_app", c.Workers.FlyApp)
	r.Workers.Image = sub("workers.image", c.Workers.Image)
	if err := p.err(); err != nil {
		return nil, err
	}
	return &r, nil
}

func isPrivateKey(s string) bool {
	blk, _ := pem.Decode([]byte(s))
	if blk == nil {
		return false
	}
	if _, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return true
	}
	_, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	return err == nil
}
