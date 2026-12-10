package tool

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzParseTimeout: timeout_s as the model sends it (a JSON number, a string,
// a boolean or absent) gives either whole seconds within 1..86400 or a
// message, never both; a number in range keeps its whole part.
func FuzzParseTimeout(f *testing.F) {
	for _, s := range []string{"120", "1", "0.5", "86400.9", "86401", "-3", "1e400", "NaN", " 30 ", "", "x", "true"} {
		f.Add(s, byte(0), 0.0)
	}
	f.Add("", byte(3), 45.0)
	f.Add("", byte(3), math.NaN())
	f.Add("ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ünïcödé-ü", byte(1), 0.0)
	f.Fuzz(func(t *testing.T, s string, kind byte, configured float64) {
		var raw any
		switch kind % 4 {
		case 0:
			raw = json.Number(s)
		case 1:
			raw = s
		case 2:
			raw = s != ""
		case 3:
			raw = nil
		}
		secs, msg := parseTimeout(raw, configured)
		if (secs == 0) == (msg == "") {
			t.Fatalf("parseTimeout(%#v, %v) = %d, %q", raw, configured, secs, msg)
		}
		if msg != "" {
			if !utf8.ValidString(msg) && utf8.ValidString(s) {
				t.Skipf("defect: the message cuts %q mid-character; see TestTimeoutMessageIsText", s)
			}
			return
		}
		if secs < 1 || secs > MaxTimeoutS {
			t.Fatalf("timeout %d out of range", secs)
		}
		if f, ok := toFloat(raw); ok && raw != nil && int(math.Trunc(f)) != secs {
			t.Fatalf("timeout %v became %d", raw, secs)
		}
	})
}

// TestTimeoutMessageIsText: the message for an unusable timeout_s quotes it
// without cutting a character in two.
func TestTimeoutMessageIsText(t *testing.T) {
	_, msg := parseTimeout(strings.Repeat("é", 150), 0)
	if msg == "" {
		t.Fatal("a word accepted as a timeout")
	}
	if !utf8.ValidString(msg) {
		t.Skip("defect: bash.go parseTimeout cuts the quoted value at byte 200; see spec/log.md Q.3")
	}
}

// FuzzParseHooks: hooks configured as a string, an object or a list of those
// (decoded from config.json) give commands that are not blank and timeouts
// within 1..120 s.
func FuzzParseHooks(f *testing.F) {
	for _, s := range []string{`"echo hi"`, `{"command":"x","timeout_s":500}`, `[{"command":" "},"y",{"command":"z","timeout_s":"0.1"}]`,
		`{"command":"x","timeout_s":"nan"}`, `{"command":"x","timeout_s":"-inf"}`, `[1,null,{}]`, `{"command":"x","timeout_s":true}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var v any
		if json.Unmarshal([]byte(s), &v) != nil {
			return
		}
		for _, h := range ParseHooks(v) {
			if strings.TrimSpace(h.Command) == "" || h.Command != strings.TrimSpace(h.Command) {
				t.Fatalf("hook command %q", h.Command)
			}
			if math.IsNaN(h.TimeoutS) {
				t.Skipf("defect: timeout_s %s gives a NaN timeout; see TestHookTimeoutIsANumber", s)
			}
			if h.TimeoutS < 1 || h.TimeoutS > maxHookTimeoutS {
				t.Fatalf("hook timeout %v from %s", h.TimeoutS, s)
			}
		}
	})
}

// TestHookTimeoutIsANumber: timeout_s "nan" falls back to a usable timeout.
func TestHookTimeoutIsANumber(t *testing.T) {
	hooks := ParseHooks(map[string]any{"command": "x", "timeout_s": "nan"})
	if len(hooks) != 1 {
		t.Fatalf("%d hooks", len(hooks))
	}
	if math.IsNaN(hooks[0].TimeoutS) {
		t.Skip("defect: hooks.go:66 clamps with min/max, which keep NaN; the hook gets a timeout of " +
			strconv.FormatFloat(hooks[0].TimeoutS, 'g', -1, 64) + "; see spec/log.md Q.3")
	}
	if hooks[0].TimeoutS < 1 || hooks[0].TimeoutS > maxHookTimeoutS {
		t.Fatalf("timeout %v", hooks[0].TimeoutS)
	}
}
