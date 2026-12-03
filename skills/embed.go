// Package skills holds the agent skills that ship with Cairn, embedded in the
// cairn binary so that `cairn skill install` can put them where an agent
// (Claude Code, …) looks for them. .claude/skills/cairn-artifact is a link to
// skills/cairn-artifact, so Claude Code also finds it inside this repository.
package skills

import "embed"

// FS holds every skill directory, e.g. cairn-artifact/SKILL.md.
//
//go:embed cairn-artifact cairn-watch
var FS embed.FS
