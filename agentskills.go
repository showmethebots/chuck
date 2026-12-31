// Package chuck holds what has to be embedded from the root of the repo.
package chuck

import "embed"

// AgentSkills is the skills chuck vendors for itself, with their lock file:
// what `chuck repo add` (#115) copies into a repo, so the copy is always at
// the pin chuck reviews with. `make skills-sync` changes both.
//
//go:embed .claude/skills.json all:.claude/skills
var AgentSkills embed.FS
