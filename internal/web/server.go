// Package web is chuck's HTTP surface and process lifetime: it serves
// /healthz, the GitHub webhook, the worker run API and the dashboard
// login and pages, logs a heartbeat, and runs background jobs for its
// lifetime.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Server is the long-running process.
type Server struct {
	Log       *slog.Logger
	Interval  time.Duration
	Version   string
	BootCount int64 // boots recorded in the state DB, this one included

	// Webhook receives GitHub deliveries at POST /webhooks/github. Nil leaves
	// the route unmounted.
	Webhook http.Handler
	// Runs is the worker run API under /api/runs/, authenticated by each
	// run's own token. Nil leaves it unmounted.
	Runs http.Handler
	// Auth is the dashboard login: /login, /oauth/callback and /logout.
	// Nil leaves them unmounted.
	Auth *Auth
	// Pages is the dashboard, mounted behind Auth. Nil, or a nil Auth,
	// leaves it unmounted: no page is ever served without a login.
	Pages *Pages
	// Integrations names what the environment switched on, for /healthz.
	Integrations []string
	// Background jobs run for the daemon's lifetime and must return once
	// their context ends.
	Background []func(context.Context)

	started time.Time
	// grace is how long a shutdown waits for open requests; 0 takes
	// shutdownGrace.
	grace time.Duration
}

// shutdownGrace leaves most of fly.toml's kill_timeout to Litestream.
const shutdownGrace = 5 * time.Second

// Run serves HTTP on ln, runs Background jobs, and logs a heartbeat every
// Interval until ctx is cancelled. It returns nil on a clean shutdown, after
// every background job has returned. Cutting off a request that outlasts the
// grace is clean too: Litestream skips its last sync when chuck exits non-zero
// after a signal, and a request cut short loses nothing worth that (#130).
func (d *Server) Run(ctx context.Context, ln net.Listener) error {
	d.started = time.Now()
	srv := d.server()

	jobCtx, stopJobs := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stopJobs()
	jobs := d.Background
	if d.Auth != nil {
		// A setup apply revokes its token before the process exits.
		jobs = append(slices.Clip(jobs), d.Auth.drainSetups)
	}
	for _, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job(jobCtx)
		}()
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	d.Log.Info("daemon started", "addr", ln.Addr().String(), "version", d.Version,
		"boot_count", d.BootCount, "integrations", d.integrations())
	tick := time.NewTicker(d.Interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			grace := d.grace
			if grace == 0 {
				grace = shutdownGrace
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			err := srv.Shutdown(shutdownCtx)
			if errors.Is(err, context.DeadlineExceeded) {
				d.Log.Warn("requests still open at shutdown were cut off", "after", grace.String())
				err = srv.Close()
			}
			d.Log.Info("daemon stopped")
			return err
		case err := <-serveErr:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-tick.C:
			d.Log.Info("heartbeat",
				"boot_count", d.BootCount,
				"uptime_s", int64(time.Since(d.started).Seconds()))
		}
	}
}

func (d *Server) integrations() []string {
	if d.Integrations == nil {
		return []string{}
	}
	return d.Integrations
}

// server bounds how long a client may take to send a request. ReadTimeout
// covers the body for every route except the GitHub webhook, which bounds
// the wait for a read slot and replaces the read deadline with its own
// 10 s once it holds one (see github.Receiver).
func (d *Server) server() *http.Server {
	return &http.Server{
		Handler:           d.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
}

// Handler serves chuck's HTTP endpoints.
func (d *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{
			"status":       "ok",
			"version":      d.Version,
			"boot_count":   d.BootCount,
			"integrations": d.integrations(),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	})
	if d.Webhook != nil {
		mux.Handle("POST /webhooks/github", d.Webhook)
	}
	if d.Runs != nil {
		mux.Handle("/api/runs/", d.Runs)
	}
	if d.Auth != nil {
		d.Auth.Mount(mux)
		if d.Pages != nil {
			if err := d.Pages.Mount(mux, d.Auth); err != nil {
				d.Log.Error("dashboard pages not mounted", "err", err)
			}
		}
	}
	return nosniff(mux)
}

// nosniff stops a browser guessing a response's type from its bytes, on
// every response chuck sends.
func nosniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}
