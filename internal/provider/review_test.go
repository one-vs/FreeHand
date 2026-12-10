package provider

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestErrorTextIsCutBetweenCharacters(t *testing.T) {
	body := strings.Repeat("a", 1999) + "é and more"
	if s := newModelError(500, body).Error(); !utf8.ValidString(s) {
		t.Fatalf("model error ends in half a character: %q", s[len(s)-3:])
	}
	if s := (&StreamFailure{Body: body}).Error(); !utf8.ValidString(s) {
		t.Fatalf("stream failure ends in half a character: %q", s[len(s)-3:])
	}
}

func TestChatToolCallsWithoutIDsGetTheSameIDsStreamedOrNot(t *testing.T) {
	body := `{"model": "m", "choices": [{"index": 0, "message": {"role": "assistant", "content": null, "tool_calls": [` +
		`{"type": "function", "function": {"name": "bash", "arguments": "{}"}},` +
		`{"type": "function", "function": {"name": "read", "arguments": "{}"}}]}, "finish_reason": "tool_calls"}]}`
	resp, err := chatFromJSON([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	_, calls, _ := NewChat().Digest(resp, false)
	if len(calls) != 2 || calls[0].CallID != "call_0" || calls[1].CallID != "call_1" {
		t.Fatalf("calls: %+v", calls)
	}
}
