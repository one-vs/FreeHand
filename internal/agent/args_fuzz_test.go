package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// FuzzToolArguments: the arguments of a model's tool call are parsed exactly
// when they are JSON; written back (in every form the session files use) they
// are JSON with the same value, ASCII when asked, and writing is stable; a
// bash call is judged without a panic.
func FuzzToolArguments(f *testing.F) {
	for _, s := range []string{
		`{"command": "echo hello > hello.txt && cat hello.txt"}`,
		`{"command": "sleep 5", "timeout_s": 2}`,
		`{"command": "x", "timeout_s": "30"}`,
		`{"command": "x", "timeout_s": 1.5e3, "timeout_s": null}`,
		`{"command": 7}`, `[]`, `"str"`, `{"a": 1e400}`,
		`{"é` + `\` + `u0000` + `\` + `ud83d` + `\` + `ude00 😀": [-0.0, 1E2, 123456789012345678901234567890]}`,
		`{"a":1} trailing`, `{`, ``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		n, err := parseNode(raw)
		if (err == nil) != json.Valid(raw) {
			t.Fatalf("parseNode error %v, json.Valid %v", err, json.Valid(raw))
		}
		if err != nil {
			return
		}
		var want any
		comparable := json.Unmarshal(raw, &want) == nil // false for numbers out of float64 range
		for _, o := range []pyOpts{{}, {compact: true}, {ascii: true}, {sortKeys: true, compact: true, ascii: true}} {
			out := n.dump(o)
			if !json.Valid([]byte(out)) {
				t.Fatalf("dump(%+v) = %q, not JSON", o, out)
			}
			if o.ascii && strings.IndexFunc(out, func(r rune) bool { return r > 0x7f }) >= 0 {
				t.Fatalf("ascii dump has non-ASCII: %q", out)
			}
			if comparable {
				var got any
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("dump does not decode: %v", err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("dump(%+v) = %q, value differs from %q", o, out, raw)
				}
			}
			again, err := parseNode([]byte(out))
			if err != nil {
				t.Fatalf("dump does not parse back: %v", err)
			}
			if again.dump(o) != out {
				t.Fatalf("dump not stable: %q then %q", out, again.dump(o))
			}
		}
		_ = invalidArguments("bash", n)
		_ = fromNode(n)
	})
}
