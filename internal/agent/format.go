package agent

import (
	"encoding/json"
	"strings"

	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/transcript"
)

// ImageRemoved stands in for an image the API rejected.
const ImageRemoved = "[harness] an attached image was removed because the API rejected it as invalid image data]"

// imagePartName is how the prompt names an image item in the transcript's format.
func imagePartName(format string) string {
	switch format {
	case provider.Chat:
		return "an image_url part"
	case provider.Anthropic:
		return "an image block"
	}
	return "an input_image part"
}

// dataURL splits a data: URL into its media type and base64 data.
func dataURL(url string) (media, data string, ok bool) {
	if !strings.HasPrefix(url, "data:") || !strings.Contains(url, ";base64,") {
		return "", "", false
	}
	media, data, _ = strings.Cut(url[5:], ";base64,")
	return media, data, true
}

// userItem is a user message in the transcript's format; parts are Responses-style
// input_text / input_image parts.
func userItem(format string, parts []json.RawMessage) json.RawMessage {
	ps := make([]*node, len(parts))
	for i, p := range parts {
		ps[i] = mustNode(p)
	}
	switch format {
	case provider.Chat:
		allText := true
		for _, p := range ps {
			if p.typ() != "input_text" {
				allText = false
			}
		}
		if allText {
			var b strings.Builder
			for _, p := range ps {
				b.WriteString(p.get("text").str())
			}
			return newObj("role", "user", "content", b.String()).rawMsg()
		}
		content := make([]any, 0, len(ps))
		for _, p := range ps {
			if p.typ() == "input_image" {
				content = append(content, newObj("type", "image_url", "image_url", newObj("url", nodeOrNil(p.get("image_url")))))
			} else {
				content = append(content, newObj("type", "text", "text", p.get("text").str()))
			}
		}
		return newObj("role", "user", "content", content).rawMsg()
	case provider.Anthropic:
		content := make([]any, 0, len(ps))
		for _, p := range ps {
			if p.typ() == "input_image" {
				if media, data, ok := dataURL(p.get("image_url").str()); ok {
					content = append(content, newObj("type", "image", "source",
						newObj("type", "base64", "media_type", media, "data", data)))
					continue
				}
			}
			content = append(content, newObj("type", "text", "text", p.get("text").str()))
		}
		return newObj("role", "user", "content", content).rawMsg()
	}
	content := make([]any, len(ps))
	for i, p := range ps {
		content[i] = p
	}
	return newObj("type", "message", "role", "user", "content", content).rawMsg()
}

func nodeOrNil(n *node) any {
	if n == nil {
		return nil
	}
	return n
}

func (o *obj) rawMsg() json.RawMessage { return json.RawMessage(o.dump()) }

// textPart is an input_text part.
func textPart(text string) json.RawMessage {
	return newObj("type", "input_text", "text", text).rawMsg()
}

// noteItem is a harness note: a developer message (Responses) or user text.
func noteItem(format, text string) json.RawMessage {
	switch format {
	case provider.Chat:
		return newObj("role", "user", "content", text).rawMsg()
	case provider.Anthropic:
		return newObj("role", "user", "content", []any{newObj("type", "text", "text", text)}).rawMsg()
	}
	return newObj("type", "message", "role", "developer", "content",
		[]any{newObj("type", "input_text", "text", text)}).rawMsg()
}

// addNote appends a harness note. On Claude models that take a mid-conversation
// system message it is one (merged into a system message right before it) after a
// user message; anywhere else it is user text.
func addNote(format, model string, items transcript.Items, text string) transcript.Items {
	if format == provider.Anthropic && provider.TakesSystem(model) && len(items) > 0 {
		last := mustNode(items[len(items)-1])
		role := last.get("role").str()
		if role == "system" && last.get("content").isStr() {
			last.set("content", strNode(last.get("content").str()+"\n"+text))
			items[len(items)-1] = last.raw()
			return items
		}
		if role == "user" {
			return append(items, newObj("role", "system", "content", text).rawMsg())
		}
	}
	return append(items, noteItem(format, text))
}

// toolResult is the item that answers a tool call.
func toolResult(format string, callID json.RawMessage, output string) json.RawMessage {
	f := format
	if f == "" {
		f = transcript.FormatResponses
	}
	return transcript.ToolResult(f, callID, output)
}

// stripImages replaces every image in items with a text stand-in; it returns how
// many were removed.
func stripImages(format string, items transcript.Items) int {
	removed := 0
	var clean func(content *node) *node
	clean = func(content *node) *node {
		out := &node{kind: 'a', elems: []*node{}}
		for _, b := range content.elems {
			t := b.typ()
			switch {
			case b.kind == 'o' && format == provider.Responses && t == "input_image":
				removed++
				out.elems = append(out.elems, mustNode(newObj("type", "input_text", "text", ImageRemoved).rawMsg()))
			case b.kind == 'o' && format == provider.Chat && (t == "image_url" || t == "input_image" || t == "image"):
				removed++
				out.elems = append(out.elems, mustNode(newObj("type", "text", "text", ImageRemoved).rawMsg()))
			case b.kind == 'o' && format == provider.Anthropic && t == "image":
				removed++
				out.elems = append(out.elems, mustNode(newObj("type", "text", "text", ImageRemoved).rawMsg()))
			case b.kind == 'o' && format == provider.Anthropic && t == "tool_result" && b.get("content") != nil &&
				b.get("content").kind == 'a':
				b.set("content", clean(b.get("content")))
				out.elems = append(out.elems, b)
			default:
				out.elems = append(out.elems, b)
			}
		}
		return out
	}
	for i, it := range items {
		n := mustNode(it)
		c := n.get("content")
		if c == nil || c.kind != 'a' {
			continue
		}
		before := removed
		n.set("content", clean(c))
		if removed != before {
			items[i] = n.raw()
		}
	}
	return removed
}

// stripReasoning removes earlier reasoning from items (reasoning items, reasoning
// fields of Chat messages, thinking blocks); it returns the items and how many
// were removed.
func stripReasoning(format string, items transcript.Items) (transcript.Items, int) {
	removed := 0
	switch format {
	case provider.Chat:
		for i, it := range items {
			n := mustNode(it)
			changed := false
			for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
				if n.del(k) {
					removed++
					changed = true
				}
			}
			if changed {
				items[i] = n.raw()
			}
		}
		return items, removed
	case provider.Anthropic:
		for i, it := range items {
			n := mustNode(it)
			c := n.get("content")
			if n.get("role").str() != "assistant" || c == nil || c.kind != 'a' {
				continue
			}
			kept := &node{kind: 'a', elems: []*node{}}
			for _, b := range c.elems {
				if b.kind == 'o' && (b.typ() == "thinking" || b.typ() == "redacted_thinking") {
					removed++
					continue
				}
				kept.elems = append(kept.elems, b)
			}
			if len(kept.elems) != len(c.elems) {
				n.set("content", kept)
				items[i] = n.raw()
			}
		}
		return items, removed
	}
	out := items[:0:0]
	for _, it := range items {
		if mustNode(it).typ() == "reasoning" {
			removed++
			continue
		}
		out = append(out, it)
	}
	return out, removed
}

// toResponsesView renders items of any format as Responses-shaped nodes, as far as
// a text summary of the conversation needs (roles, texts, calls, results).
func toResponsesView(format string, items transcript.Items) []*node {
	var out []*node
	msg := func(role string, parts []any) *node {
		return mustNode(newObj("type", "message", "role", role, "content", parts).rawMsg())
	}
	textParts := func(kind string, blocks []*node) []any {
		var parts []any
		for _, b := range blocks {
			t := b.typ()
			if (t == "text" || t == "input_text" || t == "output_text") && b.get("text").truthy() {
				parts = append(parts, newObj("type", kind, "text", b.get("text").str()))
			}
		}
		return parts
	}
	switch format {
	case provider.Chat:
		for _, raw := range items {
			it := mustNode(raw)
			role, c := it.get("role").str(), it.get("content")
			switch role {
			case "system", "developer":
				out = append(out, msg("developer", []any{newObj("type", "input_text", "text", plainText(c))}))
			case "user":
				var parts []any
				if c.isStr() {
					parts = []any{newObj("type", "input_text", "text", c.str())}
				} else if c != nil {
					parts = textParts("input_text", c.elems)
				}
				if len(parts) > 0 {
					out = append(out, msg("user", parts))
				}
			case "assistant":
				if t := plainText(c); t != "" {
					out = append(out, msg("assistant", []any{newObj("type", "output_text", "text", t)}))
				}
				if tc := it.get("tool_calls"); tc != nil {
					for _, call := range tc.elems {
						fn := call.get("function")
						args := fn.get("arguments").str()
						if !fn.get("arguments").truthy() {
							args = "{}"
						}
						out = append(out, mustNode(newObj("type", "function_call", "call_id", nodeOrNil(call.get("id")),
							"name", nodeOrNil(fn.get("name")), "arguments", args).rawMsg()))
					}
				}
			case "tool":
				o := c.str()
				if !c.isStr() {
					o = plainText(c)
				}
				out = append(out, mustNode(newObj("type", "function_call_output", "call_id", nodeOrNil(it.get("tool_call_id")),
					"output", o).rawMsg()))
			}
		}
		return out
	case provider.Anthropic:
		for _, raw := range items {
			it := mustNode(raw)
			role, c := it.get("role").str(), it.get("content")
			if role == "system" {
				out = append(out, msg("developer", []any{newObj("type", "input_text", "text", plainText(c))}))
				continue
			}
			var blocks []*node
			if c.isStr() {
				blocks = []*node{mustNode(newObj("type", "text", "text", c.str()).rawMsg())}
			} else if c != nil {
				for _, b := range c.elems {
					if b.kind == 'o' {
						blocks = append(blocks, b)
					}
				}
			}
			switch role {
			case "assistant":
				var texts []any
				for _, b := range blocks {
					switch b.typ() {
					case "text":
						if b.get("text").truthy() {
							texts = append(texts, newObj("type", "output_text", "text", b.get("text").str()))
						}
					case "tool_use":
						if len(texts) > 0 {
							out = append(out, msg("assistant", texts))
							texts = nil
						}
						in := b.get("input")
						args := "{}"
						if in.truthy() {
							args = in.dump(pyOpts{})
						}
						out = append(out, mustNode(newObj("type", "function_call", "call_id", nodeOrNil(b.get("id")),
							"name", nodeOrNil(b.get("name")), "arguments", args).rawMsg()))
					}
				}
				if len(texts) > 0 {
					out = append(out, msg("assistant", texts))
				}
			case "user":
				var parts []any
				for _, b := range blocks {
					if b.typ() == "tool_result" {
						rc := b.get("content")
						text := ""
						if rc != nil && rc.kind == 'a' {
							text = plainText(rc)
						} else if rc.truthy() {
							text = rc.str()
						}
						out = append(out, mustNode(newObj("type", "function_call_output", "call_id",
							nodeOrNil(b.get("tool_use_id")), "output", text).rawMsg()))
						continue
					}
					parts = append(parts, textParts("input_text", []*node{b})...)
				}
				if len(parts) > 0 {
					out = append(out, msg("user", parts))
				}
			}
		}
		return out
	}
	for _, raw := range items {
		out = append(out, mustNode(raw))
	}
	return out
}

// plainText joins the texts of a content value (a string, or parts of type text,
// input_text, output_text).
func plainText(c *node) string {
	if c == nil {
		return ""
	}
	if c.isStr() {
		return c.s
	}
	if c.kind != 'a' {
		return ""
	}
	var b strings.Builder
	for _, p := range c.elems {
		t := p.typ()
		if p.kind == 'o' && (t == "text" || t == "input_text" || t == "output_text") {
			b.WriteString(p.get("text").str())
		}
	}
	return b.String()
}

// UserText is a user message holding text in the given wire format.
func UserText(format, text string) json.RawMessage {
	return userItem(format, []json.RawMessage{textPart(text)})
}
