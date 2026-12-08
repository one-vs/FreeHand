package provider

import "testing"

func TestNewKnowsAllFormats(t *testing.T) {
	for _, f := range []string{Responses, Chat, Anthropic} {
		p, err := New(f)
		if err != nil || p.Format() != f {
			t.Errorf("New(%q) = %v, %v", f, p, err)
		}
	}
	if _, err := New("nope"); err == nil {
		t.Error("unknown format accepted")
	}
}
