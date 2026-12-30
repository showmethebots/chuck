// Command chuck runs the agent delivery loop. The design is
// docs/superpowers/specs/2026-11-03-delivery-loop-design.md. chuck serves
// /healthz and stores signed GitHub deliveries; the loop itself (the
// executor and the tick in internal/engine) and the dashboard turn on only
// when every ${VAR} config/chuck.yaml names outside setup_app is set. Until then deliveries are stored
// as handled and nothing acts on them.
//
//	chuck run       start the server (default)
//	chuck validate [loop.json ...]  check config/chuck.yaml and any loop.json files given, then exit
//	chuck repo doctor [flags] owner/repo
//	                                 read a repo and say whether it is ready for chuck (#96), then exit
//	chuck repo add [--apply] [flags] owner/repo
//	                                 plan or make a repo's setup for chuck (#115), then exit
//	chuck repo new [--apply] [flags] owner/name
//	                                 plan or create a new repo set up for chuck (#144, #145), then exit
//	chuck repo org-setup [--apply] org
//	                                 plan or make an org's one-time gate setup (#114), then exit
//	chuck warden-check               the warden's rules (#200), which chuck runs in a process of
//	                                 their own; not for a person
//	chuck powers-check               the powers check (#196), run the same way
//
// Environment, read from the process and then from ./.env if it exists. A
// variable already set in the process wins over the same one in .env.
//
//	CHUCK_CONFIG_DIR           directory holding chuck.yaml (default ./config)
//	CHUCK_DB_PATH              SQLite state file (default ./data/chuck.db)
//	CHUCK_HEARTBEAT            heartbeat interval as a Go duration (default 1m)
//	PORT                       HTTP listen port (default 8080)
//	GITHUB_APP_WEBHOOK_SECRET  turns on POST /webhooks/github; deliveries must be signed with it
//	CHUCK_WEBHOOK_ALLOW_ANY_IP 1 accepts deliveries from any IP, for local development through a
//	                           tunnel; otherwise Fly-Client-IP must be in GitHub's hook ranges
//
// Workers launch only when the loop is on and one launcher is configured.
// Without one, launch effects fail on their transition rows and escalate.
//
//	CHUCK_PUBLIC_URL           chuck as a worker reaches it (https, or http on localhost); workers
//	                           call the run API and the Claude proxy under it
//	FLY_WORKERS_API_TOKEN      launches workers as Machines in workers.fly_app; a token scoped to
//	                           that app, never given to a worker
//	CHUCK_WORKER_REGION        Fly region for worker Machines (default: Fly chooses)
//	CHUCK_WORKER_LOCAL_BIN     launches workers as child processes of this binary, for a laptop
//	LOOP_ENV_<OWNER>_<REPO>    a repo's validate credentials as dotenv lines, served only in a
//	                           validate run's spec
//	ANTHROPIC_API_KEY          the Console key the Claude proxy uses first; never given to a worker
//	CLAUDE_CODE_OAUTH_TOKEN    the proxy's fallback when the key is unset, out of credit or at a
//	                           spend limit; never given to a worker. With neither, every
//	                           launch escalates
//	OPENAI_API_KEY             turns on the warden's reviewer (#200), the model warden.model in
//	                           config/chuck.yaml names; never given to a worker. Without it the
//	                           warden holds every kernel change it judges, in shadow
//
// config/chuck.yaml names the rest as ${VAR} references, and the loop is on
// only when all of them outside setup_app are set. docs/phase-0-human-steps.md sets them in
// production.
//
//	GITHUB_APP_ID              the loop's GitHub App (apps[].app_id)
//	GITHUB_APP_PRIVATE_KEY     that App's private key, PEM; chuck's own and never given to a worker
//	GITHUB_OAUTH_CLIENT_ID     that App's OAuth client, for the dashboard login
//	GITHUB_OAUTH_CLIENT_SECRET that OAuth client's secret
//	CHUCK_SETUP_CLIENT_ID      the chuck-setup App's client id (setup_app); the loop does not wait for it
//	CHUCK_SETUP_CLIENT_SECRET  that App's client secret, needed to revoke a sign-in
//	CHUCK_WORKER_IMAGE         the worker image (workers.image); CI's deploy job sets it to the
//	                           image it pushed from the same commit, so a hand deploy leaves it unset
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/doctor"
	"github.com/showmethebots/chuck/internal/engine"
	"github.com/showmethebots/chuck/internal/github"
	"github.com/showmethebots/chuck/internal/memory"
	"github.com/showmethebots/chuck/internal/openai"
	"github.com/showmethebots/chuck/internal/wardenproc"
	"github.com/showmethebots/chuck/internal/web"
	"github.com/showmethebots/chuck/internal/worker"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// chuck starts these itself, with nothing in their environment, so they
	// come before .env is read.
	if len(os.Args) == 2 && wardenproc.Is(os.Args[1]) {
		if err := wardenproc.Main(os.Args[1], os.Stdin, os.Stdout); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := loadDotenv(".env"); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "load .env: %v\n", err)
		os.Exit(1)
	}
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// loadDotenv copies variables from the file at path into the process
// environment, leaving any already set alone. A missing file is not an error:
// production has none and takes its environment from Fly secrets.
func loadDotenv(path string) error {
	err := godotenv.Load(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "run"
	if len(args) > 0 {
		cmd = args[0]
	}
	log := slog.New(slog.NewJSONHandler(stdout, nil)).With("app", "chuck")
	configDir := envOr(getenv, "CHUCK_CONFIG_DIR", "config")

	switch cmd {
	case "validate":
		return runValidate(configDir, args[1:], stdout, stderr)
	case "repo":
		return runRepo(ctx, args[1:], getenv, configDir, stdout, stderr)
	case "run":
		if err := runServer(ctx, log, getenv, configDir); err != nil {
			log.Error("server failed", "err", err.Error())
			return 1
		}
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q; want run, validate or repo\n", cmd)
		return 2
	}
}

// retiredConfig names files from the project-manager framing. A config
// directory still carrying one was built for a chuck that no longer exists,
// so refusing it beats silently ignoring rules someone expects to hold.
var retiredConfig = []string{"routes.yaml", "policy.yaml", "slack.yaml"}

// checkConfigDir checks dir/chuck.yaml without resolving its ${VAR}
// references (CI has none of the secrets) and refuses a directory that
// still holds a retired file.
func checkConfigDir(dir string) (*config.Chuck, error) {
	var errs []error
	for _, name := range retiredConfig {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			errs = append(errs, fmt.Errorf("%s is retired with the project-manager framing; delete it", name))
		}
	}
	c, err := config.LoadChuck(dir)
	if err != nil {
		errs = append(errs, err)
	}
	return c, errors.Join(errs...)
}

// runValidate checks the config directory and each loop.json named, and
// reports every file's problems before exiting.
func runValidate(configDir string, loopFiles []string, stdout, stderr io.Writer) int {
	code := 0
	chuckCfg, err := checkConfigDir(configDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "invalid config in %s:\n%v\n", configDir, err)
		code = 1
	} else {
		_, _ = fmt.Fprintf(stdout, "config in %s is valid\n", configDir)
	}
	for _, f := range loopFiles {
		b, err := os.ReadFile(f)
		if err == nil {
			var l *config.Loop
			if l, err = config.ParseLoop(b); err == nil && chuckCfg != nil {
				// The builders it names must be ones chuck.yaml lists.
				err = chuckCfg.CheckLoop(l)
			}
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "invalid loop config %s:\n%v\n", f, err)
			code = 1
			continue
		}
		_, _ = fmt.Fprintf(stdout, "loop config %s is valid\n", f)
	}
	return code
}

func runServer(ctx context.Context, log *slog.Logger, getenv func(string) string, configDir string) error {
	// Structure only: the secrets chuck.yaml names are resolved when the
	// loop starts using them, so a deploy before they are set still serves
	// /healthz and the webhook.
	chuckCfg, err := checkConfigDir(configDir)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	interval, err := time.ParseDuration(envOr(getenv, "CHUCK_HEARTBEAT", "1m"))
	if err != nil {
		return fmt.Errorf("CHUCK_HEARTBEAT: %w", err)
	}
	secret := getenv("GITHUB_APP_WEBHOOK_SECRET")

	dbPath := envOr(getenv, "CHUCK_DB_PATH", "data/chuck.db")
	store, err := memory.Open(ctx, dbPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Error("close state db", "err", err.Error())
		}
	}()
	boots, err := store.RecordBoot(ctx, version)
	if err != nil {
		return fmt.Errorf("record boot: %w", err)
	}

	ln, err := net.Listen("tcp", ":"+envOr(getenv, "PORT", "8080"))
	if err != nil {
		return err
	}
	srv := &web.Server{
		Log: log, Interval: interval, Version: version, BootCount: boots,
		Integrations: integrations(secret),
	}
	eng, workers, err := newEngine(chuckCfg, getenv, store, log)
	if err != nil {
		return err
	}
	if eng != nil {
		srv.Background = append(srv.Background, eng.Run, eng.RunWarden)
		srv.Integrations = append(srv.Integrations, "loop")
	}
	srv.Auth, srv.Pages = newDashboard(chuckCfg, getenv, store, eng, log)
	if srv.Pages != nil {
		srv.Integrations = append(srv.Integrations, "dashboard")
	}
	if workers != nil {
		srv.Runs = workers.Handler()
		srv.Background = append(srv.Background, workers.Watch)
		srv.Integrations = append(srv.Integrations, "workers")
	}
	if secret != "" {
		rcv := &github.Receiver{Secret: []byte(secret), Store: store, Log: log}
		if eng != nil {
			rcv.Notify = eng.Notify
		}
		if getenv("CHUCK_WEBHOOK_ALLOW_ANY_IP") == "1" {
			rcv.AllowAnyIP = true
			log.Warn("CHUCK_WEBHOOK_ALLOW_ANY_IP=1: webhooks are accepted from ANY IP address, not only GitHub's. " +
				"Local development only; never set this in production.")
		} else {
			rcv.Allow = github.NewAllowlist()
			go rcv.Allow.Run(ctx, log, &http.Client{Timeout: 30 * time.Second}, github.MetaURL, 24*time.Hour)
		}
		srv.Webhook = rcv
	}
	return srv.Run(ctx, ln)
}

// newEngine builds the loop from config/chuck.yaml once every reference in
// it outside setup_app resolves, OAuth ones included, so the loop never runs half
// configured. With any unset or malformed it returns nil and logs which
// (never a value): /healthz and the webhook keep serving either way. The
// workers come with it when a launcher is configured.
func newEngine(c *config.Chuck, getenv func(string) string, store *memory.Store, log *slog.Logger) (*engine.Engine, *worker.Manager, error) {
	r, err := c.Resolve(getenv)
	if err != nil {
		log.Warn("loop off: config/chuck.yaml is not fully resolved", "why", err.Error())
		return nil, nil, nil
	}
	src := &engine.AppSource{ByOwner: map[string]*github.App{}}
	for _, a := range r.Apps {
		id, err := strconv.ParseInt(a.AppID, 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("app %s: app_id: %w", a.Owner, err)
		}
		key, err := github.ParsePrivateKey([]byte(a.PrivateKey))
		if err != nil {
			return nil, nil, fmt.Errorf("app %s: %w", a.Owner, err)
		}
		src.ByOwner[a.Owner] = &github.App{ID: id, Key: key}
		src.Order = append(src.Order, a.Owner)
	}
	humans := make([]int64, 0, len(r.Humans))
	for _, h := range r.Humans {
		humans = append(humans, h.ID)
	}
	log.Info("loop on", "apps", src.Order, "tick", r.Tick.Std().String())
	eng := &engine.Engine{
		Store: store, GitHub: src, Humans: humans, Builders: r.Builders, Log: log,
		CodeOwner: r.CodeOwner, ChuckAppIDs: chuckAppIDs(r.Apps),
		Tick: r.Tick.Std(), Retention: r.WebhookRetention.Std(), Examine: wardenproc.Runner{}.Examine, Scan: wardenproc.Runner{}.Scan,
	}
	// The warden (#200) runs either way: with no key its reviewer is off,
	// and it says so rather than pass anything.
	if key := getenv("OPENAI_API_KEY"); key != "" && r.Warden != nil {
		eng.Reviewer, eng.Warden = &openai.Client{Key: key}, r.Warden
		log.Info("warden's reviewer on", "model", r.Warden.Model, "monthly_usd", r.Warden.MonthlyUSD)
	} else {
		log.Info("warden's reviewer off: set OPENAI_API_KEY and the warden section of config/chuck.yaml")
	}
	l, err := newLauncher(r, getenv)
	if err != nil {
		return nil, nil, err
	}
	if l == nil {
		log.Warn("workers off: set FLY_WORKERS_API_TOKEN or CHUCK_WORKER_LOCAL_BIN, and CHUCK_PUBLIC_URL; " +
			"until then every launch fails on its transition row")
		return eng, nil, nil
	}
	pub, err := publicURL(getenv("CHUCK_PUBLIC_URL"))
	if err != nil {
		return nil, nil, err
	}
	m := &worker.Manager{
		Store: store, Launcher: l, Tokens: src, Verdicts: eng, URL: pub,
		Image: r.Workers.Image, WallClockCeiling: r.Workers.WallClockCeiling.Std(), Spend: r.Spend,
		Claude: worker.Claude{APIKey: getenv("ANTHROPIC_API_KEY"), OAuthToken: getenv("CLAUDE_CODE_OAUTH_TOKEN")},
		Getenv: getenv, Log: log,
	}
	eng.Launcher = m
	log.Info("workers on", "launcher", fmt.Sprintf("%T", l), "url", pub)
	return eng, m, nil
}

// newDashboard builds the dashboard's login and pages when the loop is
// on, so it never serves without the OAuth client and humans
// config/chuck.yaml names. The login uses the first app's OAuth client,
// and button presses go through the engine's transition table as the
// session's user. With the loop off it returns nil for both, and
// web.Server mounts neither: no page is served without a login.
func newDashboard(c *config.Chuck, getenv func(string) string, store *memory.Store, eng *engine.Engine, log *slog.Logger) (*web.Auth, *web.Pages) {
	if eng == nil {
		return nil, nil
	}
	r, err := c.Resolve(getenv)
	if err != nil || len(r.Apps) == 0 {
		return nil, nil
	}
	humans := map[int64]bool{}
	for _, h := range r.Humans {
		humans[h.ID] = true
	}
	auth := &web.Auth{
		ClientID: r.Apps[0].OAuthClientID, ClientSecret: r.Apps[0].OAuthClientSecret,
		IsHuman:  func(id int64) bool { return humans[id] },
		Sessions: store, Log: log,
	}
	pages := &web.Pages{
		Store: store, Actions: eng, Issues: eng, Log: log, IssueAuthors: r.IssueAuthors,
		MonthlyCapUSD: r.Spend.MonthlyUSD, PerRepoCapUSD: r.Spend.PerRepoMonthlyUSD,
		WardenCapUSD: wardenCap(r.Warden),
		Survey:       doctor.SurveyOptions{Chuck: r, ChuckAppIDs: chuckAppIDs(r.Apps)},
	}
	// Resolved from c: Resolve's copy leaves setup_app out.
	if sc, err := c.ResolveSetupApp(getenv); err != nil {
		log.Info("dashboard setup off", "why", err.Error())
	} else {
		auth.Setup = newSetupApp(sc)
	}
	log.Info("dashboard on", "oauth_app", r.Apps[0].Owner)
	return auth, pages
}

// wardenCap is the warden's monthly cap, 0 when it has no settings.
func wardenCap(w *config.Warden) float64 {
	if w == nil {
		return 0
	}
	return w.MonthlyUSD
}

// chuckAppIDs is chuck's App id by the lowercased owner it serves, for
// doctor's chuck-gated checks. newEngine has already refused a bad id.
func chuckAppIDs(apps []config.App) map[string]int64 {
	out := map[string]int64{}
	for _, a := range apps {
		if id, err := strconv.ParseInt(a.AppID, 10, 64); err == nil {
			out[strings.ToLower(a.Owner)] = id
		}
	}
	return out
}

// newLauncher picks the one launcher the environment names.
func newLauncher(r *config.Chuck, getenv func(string) string) (worker.Launcher, error) {
	fly, local := getenv("FLY_WORKERS_API_TOKEN"), getenv("CHUCK_WORKER_LOCAL_BIN")
	switch {
	case fly != "" && local != "":
		return nil, errors.New("set FLY_WORKERS_API_TOKEN or CHUCK_WORKER_LOCAL_BIN, not both")
	case fly != "":
		return &worker.Fly{App: r.Workers.FlyApp, Token: fly, Region: getenv("CHUCK_WORKER_REGION")}, nil
	case local != "":
		return &worker.Local{Bin: local}, nil
	}
	return nil, nil
}

// publicURL checks CHUCK_PUBLIC_URL. A worker sends its run token to it,
// so it is https, or plain http only to this machine for local testing.
func publicURL(v string) (string, error) {
	if v == "" {
		return "", errors.New("CHUCK_PUBLIC_URL: required when a worker launcher is set")
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("CHUCK_PUBLIC_URL: want a bare origin like https://chuck.example.com, got %q", v)
	}
	host := u.Hostname()
	local := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return "", fmt.Errorf("CHUCK_PUBLIC_URL: want https (http only on localhost), got %q", v)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// integrations names what the environment switched on, for logs and
// /healthz.
func integrations(webhookSecret string) []string {
	n := []string{}
	if webhookSecret != "" {
		n = append(n, "github_webhook")
	}
	return n
}

func envOr(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}
