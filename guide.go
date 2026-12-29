// Package preflight holds the guide that ships inside the image.
package preflight

import _ "embed"

// Guide is AGENTS.md, so that an agent with only the image can read it too.
//
//go:embed AGENTS.md
var Guide string
