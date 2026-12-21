package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
	"github.com/showmethebots/chuck/internal/github"
)

// builderCheckTTL is how long chuck trusts one read of a builder App's
// permissions, passed or refused. An App's owner can widen its
// permissions at any time; a fresh read every 15 minutes bounds how long
// chuck assigns on a stale pass.
const builderCheckTTL = 15 * time.Minute

// builderRetryTTL is how long chuck trusts a read that still failed for a
// transient reason after its retries. It is short so a blip clears soon,
// and not zero so an outage costs one read per builder, not one per item:
// the check runs for every input while the engine holds its lock.
const builderRetryTTL = 2 * time.Minute

// forbiddenBuilderPermissions are the permissions a builder App may not
// hold, at any level unless the level is named: see the spec's
// "Builders". statuses write or checks write would let it forge chuck/loop,
// actions write would let it dispatch deploy-prod with its own head, and
// workflows or administration would let it change what guards the repo.
// organization_administration write manages org rulesets, their bypass
// list and required checks, so it is refused too. Org rulesets can target
// repos by custom property, so repository_custom_properties write or any
// organization_custom_properties would let it move the repo out from
// under a ruleset.
//
// allow names the one level that is safe though the permission is
// refused otherwise. statuses read is allowed (#95): reading a commit's
// statuses cannot forge chuck/loop, only writing one can, and a shared
// builder App reads them so its host can tell whether a PR is idle. The
// rest of statuses stays refused, so write, admin and any level GitHub
// adds later fail closed.
var forbiddenBuilderPermissions = []struct{ name, level, allow string }{
	{"statuses", "", "read"},
	{"checks", "write", ""},
	{"actions", "write", ""},
	{"workflows", "", ""},
	{"administration", "", ""},
	{"organization_administration", "write", ""},
	{"repository_custom_properties", "write", ""},
	{"organization_custom_properties", "", ""},
}

// builderReadWaits are the pauses before each retry of a builder read
// that failed for a reason that may pass (a 5xx, a rate limit, no answer
// at all), so one blip does not refuse every builder at once.
var builderReadWaits = []time.Duration{500 * time.Millisecond, 2 * time.Second}

type builderCheck struct {
	refusal string // "" passed
	at      time.Time
	ttl     time.Duration
}

// builderPermissions is the permission check for each builder the repo's
// loop.json names, read through the cache: "" passed, anything else is
// why chuck refuses it. A failed read is a refusal; chuck assigns only a
// builder whose permissions it has seen. A read that still fails for a
// transient reason after its retries is trusted only for builderRetryTTL.
func (e *Engine) builderPermissions(ctx context.Context, rc *repoCtx) map[string]string {
	if rc.cfg == nil || len(rc.cfg.Builders) == 0 {
		return nil
	}
	out := make(map[string]string, len(rc.cfg.Builders))
	for _, name := range rc.cfg.Builders {
		b, ok := e.builder(name)
		if !ok {
			out[name] = "it is not in chuck.yaml"
			continue
		}
		now := e.now()
		if c, ok := e.builderChecks[b.BotID]; ok && now.Sub(c.at) < c.ttl && now.Sub(c.at) >= 0 {
			out[name] = c.refusal
			continue
		}
		refusal, transient := e.checkBuilder(ctx, rc, b)
		out[name] = refusal
		if ctx.Err() != nil {
			// The input ended mid-read (a dashboard request closed, a worker
			// hung up): its failure says nothing about the builder, and
			// caching it would refuse the builder to every other input.
			continue
		}
		ttl := builderCheckTTL
		if transient {
			ttl = builderRetryTTL
		}
		if e.builderChecks == nil {
			e.builderChecks = map[int64]builderCheck{}
		}
		e.builderChecks[b.BotID] = builderCheck{refusal: refusal, at: now, ttl: ttl}
	}
	return out
}

func (e *Engine) builder(name string) (config.Builder, bool) {
	for _, b := range e.Builders {
		if b.Name == name {
			return b, true
		}
	}
	return config.Builder{}, false
}

// checkBuilder reads a builder App from GitHub's App endpoint, by
// the login of its bot_id, and refuses it if the App is not app_id or
// holds a forbidden permission. The refusal text names only what chuck
// configured and what GitHub's permission map says, never a raw error.
// transient says the refusal is a read that still failed, after its
// retries, for a reason that may pass.
func (e *Engine) checkBuilder(ctx context.Context, rc *repoCtx, b config.Builder) (refusal string, transient bool) {
	var u github.User
	err := e.readBuilder(ctx, func() (err error) { u, err = rc.api.UserByID(ctx, b.BotID); return err })
	if err != nil {
		e.Log.Warn("builder check: read bot user", "builder", b.Name, "bot_id", b.BotID, "err", err.Error())
		return fmt.Sprintf("chuck could not read its bot user %d", b.BotID), transientRead(err)
	}
	slug, isBot := strings.CutSuffix(u.Login, "[bot]")
	if !isBot || slug == "" || u.ID != b.BotID {
		return fmt.Sprintf("its bot_id %d is not an App's bot user", b.BotID), false
	}
	var app github.AppInfo
	err = e.readBuilder(ctx, func() (err error) { app, err = rc.api.AppBySlug(ctx, slug); return err })
	if err != nil {
		e.Log.Warn("builder check: read App", "builder", b.Name, "slug", slug, "err", err.Error())
		return fmt.Sprintf("chuck could not read its App's permissions for bot_id %d", b.BotID), transientRead(err)
	}
	if app.ID != b.AppID {
		return fmt.Sprintf("its bot_id %d belongs to App %d, not app_id %d", b.BotID, app.ID, b.AppID), false
	}
	var held []string
	for _, p := range forbiddenBuilderPermissions {
		level, ok := app.Permissions[p.name]
		if !ok || (p.level != "" && level != p.level) || (p.allow != "" && level == p.allow) {
			continue
		}
		held = append(held, p.name+": "+sanitizeLevel(level))
	}
	if len(held) == 0 {
		return "", false
	}
	slices.Sort(held)
	return "its App holds " + strings.Join(held, ", "), false
}

// readBuilder runs one builder read, trying it again after each of
// builderReadWaits while it fails for a transient reason.
func (e *Engine) readBuilder(ctx context.Context, read func() error) error {
	err := read()
	for _, d := range builderReadWaits {
		// A timeout already waited out the client's own limit; another try
		// would only hold the engine's lock longer.
		if err == nil || !transientRead(err) || timedOut(err) {
			return err
		}
		if e.sleep(ctx, d) != nil {
			return err
		}
		err = read()
	}
	return err
}

// sleep waits d, or until ctx ends. Tests replace it through sleepFn.
func (e *Engine) sleep(ctx context.Context, d time.Duration) error {
	if e.sleepFn != nil {
		return e.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// timedOut says whether a read got no answer in time.
func timedOut(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// transientRead says whether a failed GitHub read may pass if tried
// again: a 5xx, a rate limit (403 or 429), or no answer at all. Any other
// status, above all a 404 (no such App, or one chuck's token may not see),
// is GitHub's answer.
func transientRead(err error) bool {
	// http.Client's own timeout also matches DeadlineExceeded; it is a
	// read that got no answer, so it is checked first.
	if timedOut(err) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *github.APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	s := apiErr.Status
	return s >= 500 || s == http.StatusTooManyRequests || s == http.StatusForbidden
}

// sanitizeLevel keeps a permission level GitHub returned to the words it
// uses, so nothing else from the response reaches a reason.
func sanitizeLevel(level string) string {
	switch level {
	case "read", "write", "admin":
		return level
	}
	return "unknown"
}
