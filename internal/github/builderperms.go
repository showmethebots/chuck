package github

import (
	"slices"
	"strings"
)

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

// BuilderPermissionRefusal is why a builder App with these permissions
// (GitHub's permission map for it) is refused, or "" when it holds none
// of the forbidden ones. It names only permissions and their levels.
func BuilderPermissionRefusal(perms map[string]string) string {
	var held []string
	for _, p := range forbiddenBuilderPermissions {
		level, ok := perms[p.name]
		if !ok || (p.level != "" && level != p.level) || (p.allow != "" && level == p.allow) {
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
