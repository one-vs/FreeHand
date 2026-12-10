package tool

import (
	"math"
	"testing"
)

// A hook whose timeout_s is "nan" gets the default timeout.
func TestAHookWithANotANumberTimeoutGetsTheDefault(t *testing.T) {
	hooks := ParseHooks([]any{map[string]any{"command": "exit 0", "timeout_s": "nan"}})
	if len(hooks) != 1 || math.IsNaN(hooks[0].TimeoutS) || hooks[0].TimeoutS != defaultHookTimeoutS {
		t.Fatalf("hooks %+v", hooks)
	}
}
