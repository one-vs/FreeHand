package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The request sent again without stream_options is handled as a local
// engine's answer like any other: a 507 to it is the exhausted KV cache.
func TestTheRequestSentAgainWithoutStreamOptionsIsHandledAsALocalEnginesAnswer(t *testing.T) {
	refused := statusReply(400, `{"error": {"message": "Unrecognized request argument: stream_options"}}`)
	kv := statusReply(507, `{"error": {"message": "kv cache full"}}`)
	h := newHarness(t, refused, kv, kv, kv, kv, kv)
	_, err := NewChat().Call(context.Background(), chatRequest(t, h.srv.URL, map[string]any{"kv_retry_max": 0}), nil)
	var me *ModelError
	if !errors.Is(err, ErrKVExhausted) || !errors.As(err, &me) || me.Status != 507 || h.sc.count() != 2 {
		t.Fatalf("err %v, requests %d (want 2)", err, h.sc.count())
	}
}

// A Chat stream cut after its finishing chunk, before the usage and [DONE],
// is an interrupted stream, not an answer that cost nothing.
func TestAChatStreamCutBeforeItsUsageIsInterrupted(t *testing.T) {
	cut := "data: " + chatDone + "\n\n"
	_, err := chatReadStream(NewSSEReader(strings.NewReader(cut)), nil)
	if !errors.Is(err, ErrStreamInterrupted) {
		t.Fatalf("err %v", err)
	}
	withUsage := cut + `data: {"choices": [], "usage": {"prompt_tokens": 10, "completion_tokens": 2}}` + "\n\n"
	resp, err := chatReadStream(NewSSEReader(strings.NewReader(withUsage)), nil)
	if err != nil || resp.Usage.InputTokens != 10 {
		t.Fatalf("with usage, no [DONE]: %v %+v", err, resp)
	}
	resp, err = chatReadStream(NewSSEReader(strings.NewReader(cut+"data: [DONE]\n\n")), nil)
	if err != nil || resp.Status != "completed" {
		t.Fatalf("with [DONE], no usage: %v %+v", err, resp)
	}
}

// A server asking to wait a day is waited for ten minutes at most.
func TestAServersAdviceToWaitIsCapped(t *testing.T) {
	h := newHarness(t, statusReply(429, `{"error": {"message": "slow down"}}`, "Retry-After", "86400"), complete)
	if _, err := NewResponses().Call(context.Background(), h.request(nil), nil); err != nil {
		t.Fatal(err)
	}
	if got := h.layers(); got != "stream:429:10m0s" {
		t.Fatalf("retries %q", got)
	}
	f := newStreamFailure("server_overloaded", `{"error": {"retry_after_ms": 86400000}}`)
	if f.RetryAfter == nil || *f.RetryAfter != 10*time.Minute {
		t.Fatalf("retry_after_ms: %v", f.RetryAfter)
	}
}
