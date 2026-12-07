package transcript

import (
	"bytes"
	"encoding/json"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Transcript formats, named after the provider whose native items they are.
const (
	FormatResponses = "openai-responses"
	FormatChat      = "openai-chat"
	FormatAnthropic = "anthropic"
	FormatCopilot   = "copilot" // Chat Completions items
)

// NoResult is the output given to a tool call that never returned.
const NoResult = "[harness] this tool call has no result: the agent process stopped before it returned"

// idKey identifies a call id for set membership: a string by its value, anything
// else (a number, null, a missing field) by its JSON text.
func idKey(r gjson.Result) string {
	if r.Type == gjson.String {
		return "s" + r.Str
	}
	if !r.Exists() {
		return "null"
	}
	return r.Raw
}

// idRaw is the JSON of a call id as it is copied into a result; missing is null.
func idRaw(r gjson.Result) string {
	if !r.Exists() {
		return "null"
	}
	return r.Raw
}

func jsonString(s string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(b.Bytes(), "\n")
}

func build(fields ...any) json.RawMessage {
	out := []byte("{}")
	for i := 0; i < len(fields); i += 2 {
		var raw []byte
		switch v := fields[i+1].(type) {
		case string:
			raw = jsonString(v)
		case []byte:
			raw = v
		}
		out, _ = sjson.SetRawBytes(out, fields[i].(string), raw)
	}
	return out
}

func get(it json.RawMessage, path string) gjson.Result { return gjson.GetBytes(it, path) }

func isChat(format string) bool { return format == FormatChat || format == FormatCopilot }

// ToolResult returns the item that answers call id (raw JSON of the id) with output.
func ToolResult(format string, id json.RawMessage, output string) json.RawMessage {
	switch {
	case format == FormatAnthropic:
		block := build("type", "tool_result", "tool_use_id", []byte(id), "content", output)
		return build("role", "user", "content", append(append([]byte("["), block...), ']'))
	case isChat(format):
		return build("role", "tool", "tool_call_id", []byte(id), "content", output)
	default:
		return build("type", "function_call_output", "call_id", []byte(id), "output", output)
	}
}

// OpenCalls returns the ids (raw JSON) of tool calls in items that have no result,
// in transcript order.
func OpenCalls(format string, items Items) []json.RawMessage {
	answered := map[string]bool{}
	var calls []gjson.Result
	for _, it := range items {
		switch {
		case format == FormatAnthropic:
			c := get(it, "content")
			if !c.IsArray() {
				continue
			}
			role := get(it, "role").String()
			c.ForEach(func(_, b gjson.Result) bool {
				if !b.IsObject() {
					return true
				}
				t := b.Get("type").String()
				if role == "user" && t == "tool_result" {
					answered[idKey(b.Get("tool_use_id"))] = true
				} else if role == "assistant" && t == "tool_use" {
					calls = append(calls, b.Get("id"))
				}
				return true
			})
		case isChat(format):
			switch get(it, "role").String() {
			case "tool":
				answered[idKey(get(it, "tool_call_id"))] = true
			case "assistant":
				calls = append(calls, chatCalls(it)...)
			}
		default:
			switch get(it, "type").String() {
			case "function_call_output":
				answered[idKey(get(it, "call_id"))] = true
			case "function_call":
				calls = append(calls, get(it, "call_id"))
			}
		}
	}
	var open []json.RawMessage
	for _, c := range calls {
		if !answered[idKey(c)] {
			open = append(open, json.RawMessage(idRaw(c)))
		}
	}
	return open
}

// chatCalls returns the ids of an assistant message's tool_calls.
func chatCalls(it json.RawMessage) []gjson.Result {
	var ids []gjson.Result
	get(it, "tool_calls").ForEach(func(_, c gjson.Result) bool {
		if c.IsObject() {
			ids = append(ids, c.Get("id"))
		}
		return true
	})
	return ids
}

// PairCalls gives every tool call without a result an error result reading text,
// placed where the format requires it, and returns the new items and how many
// results were added. Existing items are kept byte for byte.
//
// Responses: the outputs go after the run of calls and outputs the call belongs to.
// Chat: tool messages go right after their assistant message.
// Anthropic: a user message of tool_result blocks (is_error) goes right after the
// assistant message; the API merges it with a following user message.
func PairCalls(format string, items Items, text string) (Items, int) {
	switch {
	case format == FormatAnthropic:
		return pairAnthropic(items, text)
	case isChat(format):
		return pairChat(items, text)
	default:
		return pairResponses(items, text)
	}
}

func pairResponses(items Items, text string) (Items, int) {
	have := map[string]bool{}
	for _, it := range items {
		if get(it, "type").String() == "function_call_output" {
			have[idKey(get(it, "call_id"))] = true
		}
	}
	out := make(Items, 0, len(items))
	var pending []gjson.Result
	added := 0
	flush := func() {
		for _, c := range pending {
			out = append(out, ToolResult(FormatResponses, json.RawMessage(idRaw(c)), text))
		}
		added += len(pending)
		pending = nil
	}
	for _, it := range items {
		t := get(it, "type").String()
		if len(pending) > 0 && t != "function_call" && t != "function_call_output" {
			flush()
		}
		out = append(out, it)
		if t == "function_call" && !have[idKey(get(it, "call_id"))] {
			pending = append(pending, get(it, "call_id"))
		}
	}
	flush()
	return out, added
}

func missingSet(format string, items Items) map[string]bool {
	m := map[string]bool{}
	for _, id := range OpenCalls(format, items) {
		m[idKey(gjson.ParseBytes(id))] = true
	}
	return m
}

func pairChat(items Items, text string) (Items, int) {
	missing := missingSet(FormatChat, items)
	out := make(Items, 0, len(items))
	added := 0
	for _, it := range items {
		out = append(out, it)
		if get(it, "role").String() != "assistant" {
			continue
		}
		for _, c := range chatCalls(it) {
			if missing[idKey(c)] {
				out = append(out, ToolResult(FormatChat, json.RawMessage(idRaw(c)), text))
				added++
			}
		}
	}
	return out, added
}

func pairAnthropic(items Items, text string) (Items, int) {
	missing := missingSet(FormatAnthropic, items)
	out := make(Items, 0, len(items))
	added := 0
	for _, it := range items {
		out = append(out, it)
		c := get(it, "content")
		if get(it, "role").String() != "assistant" || !c.IsArray() {
			continue
		}
		var blocks [][]byte
		c.ForEach(func(_, b gjson.Result) bool {
			if b.IsObject() && b.Get("type").String() == "tool_use" && missing[idKey(b.Get("id"))] {
				blocks = append(blocks, build("type", "tool_result", "tool_use_id", []byte(idRaw(b.Get("id"))),
					"content", text, "is_error", []byte("true")))
			}
			return true
		})
		if len(blocks) > 0 {
			content := append([]byte("["), bytes.Join(blocks, []byte(","))...)
			content = append(content, ']')
			out = append(out, build("role", "user", "content", content))
			added += len(blocks)
		}
	}
	return out, added
}
