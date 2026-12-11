package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/showmethebots/chuck/internal/config"
)

// builderCheckTTL is how long chuck trusts one read of a builder App's
// permissions, passed or refused. An App's owner can widen its
// permissions at any time; a fresh read every 15 minutes bounds how long
// chuck assigns on a stale pass.
const builderCheckTTL = 15 * time.Minute

// forbiddenBuilderPermissions are the permissions a builder App may not
// hold, at any level unless the level is named: see the spec's
// "Builders". statuses or checks write would let it forge chuck/loop,
// actions write would let it dispatch deploy-prod with its own head, and
// workflows or administration would let it change what guards the repo.
// organization_administration write manages org rulesets, their bypass
// list and required checks, so it is refused too. Org rulesets can target
// repos by custom property, so repository_custom_properties write or any
// organization_custom_properties would let it move the repo out from
// under a ruleset.
var forbiddenBuilderPermissions = []struct{ name, level string }{
	{"statuses", ""},
	{"checks", "write"},
	{"actions", "write"},
	{"workflows", ""},
	{"administration", ""},
	{"organization_administration", "write"},
	{"repository_custom_properties", "write"},
	{"organization_custom_properties", ""},
}

type builderCheck struct {
	refusal string // "" passed
	at      time.Time
}

// builderPermissions is the permission check for each builder the repo's
// loop.json names, read through the cache: "" passed, anything else is
// why chuck refuses it. A failed read is a refusal; chuck assigns only a
// builder whose permissions it has seen.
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
		now := e.Now()
		if c, ok := e.builderChecks[b.BotID]; ok && now.Sub(c.at) < builderCheckTTL && now.Sub(c.at) >= 0 {
			out[name] = c.refusal
			continue
		}
		refusal := e.checkBuilder(ctx, rc, b)
		if e.builderChecks == nil {
			e.builderChecks = map[int64]builderCheck{}
		}
		e.builderChecks[b.BotID] = builderCheck{refusal: refusal, at: now}
		out[name] = refusal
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

// checkBuilder reads a builder App from GitHub's public App endpoint, by
// the login of its bot_id, and refuses it if the App is not app_id or
// holds a forbidden permission. The refusal text names only what chuck
// configured and what GitHub's permission map says, never a raw error.
func (e *Engine) checkBuilder(ctx context.Context, rc *repoCtx, b config.Builder) string {
	u, err := rc.api.UserByID(ctx, b.BotID)
	if err != nil {
		e.Log.Warn("builder check: read bot user", "builder", b.Name, "bot_id", b.BotID, "err", err.Error())
		return fmt.Sprintf("chuck could not read its bot user %d", b.BotID)
	}
	slug, isBot := strings.CutSuffix(u.Login, "[bot]")
	if !isBot || slug == "" || u.ID != b.BotID {
		return fmt.Sprintf("its bot_id %d is not an App's bot user", b.BotID)
	}
	app, err := rc.api.AppBySlug(ctx, slug)
	if err != nil {
		e.Log.Warn("builder check: read App", "builder", b.Name, "slug", slug, "err", err.Error())
		return fmt.Sprintf("chuck could not read its App's permissions (a private App cannot be read) for bot_id %d", b.BotID)
	}
	if app.ID != b.AppID {
		return fmt.Sprintf("its bot_id %d belongs to App %d, not app_id %d", b.BotID, app.ID, b.AppID)
	}
	var held []string
	for _, p := range forbiddenBuilderPermissions {
		level, ok := app.Permissions[p.name]
		if !ok || (p.level != "" && level != p.level) {
			continue
		}
		held = append(held, p.name+": "+sanitizeLevel(level))
	}
	if len(held) == 0 {
		return ""
	}
	slices.Sort(held)
	return "its App holds " + strings.Join(held, ", ")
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
