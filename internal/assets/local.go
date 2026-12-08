// Package assets holds texts embedded in the binary.
package assets

import _ "embed"

// PromptLocal is the static system prompt of the local-engine profile. It has no
// placeholders, so its bytes are the same for every session.
//
//go:embed prompt-local.md
var PromptLocal string
