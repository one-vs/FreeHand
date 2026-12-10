package swarm

import (
	"strings"
	"testing"
)

func TestRedactHidesALongSecretThatContainsAShortOne(t *testing.T) {
	if got := Redact("failed with abcdefgh", []string{"abcd", "abcdefgh"}); strings.Contains(got, "efgh") {
		t.Fatalf("part of the long secret is left: %q", got)
	}
}
