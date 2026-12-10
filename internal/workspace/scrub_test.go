package workspace

import (
	"strings"
	"testing"
)

func TestScrubHidesALongSecretThatContainsAShortOne(t *testing.T) {
	v := &VG{Secrets: []string{"abcd", "abcdefgh"}}
	if got := v.scrub("token abcdefgh"); strings.Contains(got, "efgh") {
		t.Fatalf("part of the long secret is left: %q", got)
	}
}
