// Package assets holds files shipped inside the binary.
package assets

import _ "embed"

// Prompt is the system prompt a new session starts with (prompt.md).
//
//go:embed prompt.md
var Prompt string
