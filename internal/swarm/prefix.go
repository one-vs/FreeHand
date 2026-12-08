// Package swarm runs several agents in parallel on one repository. Every agent
// starts from the same frozen prefix (the shared plan) and works in a git
// worktree of its own; results are reported as a list of branches, not merged.
package swarm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/transcript"
)

// PrefixHeader starts the shared message. It holds nothing that depends on the
// time, the session or a path, so every agent sends the same bytes.
const PrefixHeader = "[swarm] Several agents share this plan; each works on one task of it in a git " +
	"worktree of its own. Your task follows in the next message. Change only files of your worktree.\n\n# Plan\n\n"

// Prefix is the frozen start shared by every agent of a swarm.
type Prefix struct {
	items transcript.Items
	// SHA is the sha256 of the items serialized as a JSON array.
	SHA string
}

// BuildPrefix makes the shared prefix in the wire format of the agents' provider
// and freezes it. Line endings of plan are normalized to "\n".
func BuildPrefix(format, plan string) *Prefix {
	plan = strings.TrimSpace(strings.ReplaceAll(plan, "\r\n", "\n"))
	p := &Prefix{items: transcript.Items{agent.UserText(format, PrefixHeader+plan)}}
	p.SHA = hashItems(p.items)
	return p
}

// Items returns a copy of the prefix items.
func (p *Prefix) Items() transcript.Items {
	out := make(transcript.Items, len(p.items))
	for i, it := range p.items {
		out[i] = append(json.RawMessage(nil), it...)
	}
	return out
}

// Check reports an error when the prefix no longer matches its SHA.
func (p *Prefix) Check() error {
	if hashItems(p.items) != p.SHA {
		return errors.New("swarm: the shared prefix changed after it was frozen")
	}
	return nil
}

func hashItems(items transcript.Items) string {
	raw, _ := json.Marshal(items)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// HashMessages is the sha256 of the first n messages of a chat request body, as
// sent; used to compare what the agents put on the wire.
func HashMessages(msgs []json.RawMessage, n int) string {
	if n > len(msgs) {
		n = len(msgs)
	}
	raw, _ := json.Marshal(msgs[:n])
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
