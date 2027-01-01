package skill

import _ "embed"

//go:embed SKILL.md
var Content string

//go:embed references/commands.md
var CommandsRef string

//go:embed pi-extension.ts
var PiExtension string
