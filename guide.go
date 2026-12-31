// Package preflight holds the texts that ship inside the image.
package preflight

import _ "embed"

// Guide is AGENTS.md, so that an agent with only the image can read it too.
//
//go:embed AGENTS.md
var Guide string

// Example is a values file to fill in, for people who have only the image.
//
//go:embed examples/values.yaml
var Example string
