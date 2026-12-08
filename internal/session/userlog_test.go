package session

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// UserLog.Read equals UserMessages after every append, whatever is appended:
// messages, queued ones, context-only ones, rewinds, other records, lines
// that are not JSON, a line written in two parts; and after the journal is
// replaced or cut short.
func TestUserLogFollowsTheJournal(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "log", "journal.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	u := NewUserLog(d)
	check := func(step string) {
		t.Helper()
		got, want := u.Read(), UserMessages(d)
		if len(got) != 0 || len(want) != 0 {
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s:\n got %v\nwant %v", step, got, want)
			}
		}
	}
	check("no journal")
	add := func(s string) {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(s)
		_ = f.Close()
	}
	r := rand.New(rand.NewPCG(1, 2))
	users := 0
	for i := range 600 {
		var line string
		switch k := r.IntN(10); {
		case k < 4:
			users++
			line = fmt.Sprintf(`{"ts": %d.5, "turn": %d, "kind": "user", "text": "message %d"}`, i, i, i)
		case k == 4:
			line = fmt.Sprintf(`{"ts": %d.5, "turn": %d, "kind": "user", "text": "queued %d", "queued": true}`, i, i, i)
		case k == 5:
			line = fmt.Sprintf(`{"ts": 1, "turn": %d, "kind": "user", "text": "<context>x</context>c", "context_only": true}`, i)
		case k == 6 && users > 0:
			line = fmt.Sprintf(`{"ts": 1, "turn": %d, "kind": "rewind", "users": %d}`, i, r.IntN(users))
		case k == 7:
			line = "not json"
		default:
			line = fmt.Sprintf(`{"ts": 1, "turn": %d, "kind": "tool", "output": "%s"}`, i, strings.Repeat("o", r.IntN(300)))
		}
		if r.IntN(8) == 0 { // written in two parts, read between them
			cut := r.IntN(len(line))
			add(line[:cut])
			check(fmt.Sprintf("step %d, half a line", i))
			add(line[cut:] + "\n")
		} else {
			add(line + "\n")
		}
		check(fmt.Sprintf("step %d", i))
	}
	add(`{"ts": 9, "turn": 9, "kind": "user", "text": "no newline yet"}`)
	check("a whole last line without its newline")
	add("\n")
	check("its newline")
	// replaced by a shorter journal, then by one as long but different
	if err := os.WriteFile(p, []byte(`{"ts": 1, "turn": 1, "kind": "user", "text": "fresh"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("cut short")
	raw, _ := os.ReadFile(p)
	if err := os.WriteFile(p, append(raw, []byte(strings.Repeat("x", 30)+`{"ts": 2, "turn": 2, "kind": "user", "text": "b"}`+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	check("grown")
	other := []byte(`{"ts": 1, "turn": 1, "kind": "user", "text": "other"} ` + strings.Repeat(" ", len(raw)) + "\n")
	if err := os.WriteFile(p, other, 0o644); err != nil {
		t.Fatal(err)
	}
	check("replaced")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	check("removed")
}

// After the first Read, a message costs only the lines appended since.
func TestUserLogReadsOnlyWhatWasAppended(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "log", "journal.jsonl")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	var b strings.Builder
	out := strings.Repeat("x", 2000)
	for i := range 2000 {
		fmt.Fprintf(&b, `{"ts": 1.0, "turn": %d, "kind": "user", "text": "message %d"}`+"\n", i, i)
		for j := range 5 {
			fmt.Fprintf(&b, `{"ts": 1.0, "turn": %d, "kind": "tool", "output": "%s%d"}`+"\n", i, out, j)
		}
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	allocated := func(f func()) (uint64, time.Duration) {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		t0 := time.Now()
		f()
		d := time.Since(t0)
		runtime.ReadMemStats(&m1)
		return m1.TotalAlloc - m0.TotalAlloc, d
	}
	u := NewUserLog(d)
	_, first := allocated(func() {
		if n := len(u.Read()); n != 2000 {
			t.Fatal(n)
		}
	})
	var full int
	wholeMem, whole := allocated(func() { full = len(UserMessages(d)) })
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(`{"ts": 2.0, "turn": 2000, "kind": "user", "text": "one more"}` + "\n")
	_ = f.Close()
	var got []UserMessage
	nextMem, next := allocated(func() { got = u.Read() })
	if len(got) != full+1 || got[len(got)-1].Text != "one more" {
		t.Fatalf("%d messages, last %q", len(got), got[len(got)-1].Text)
	}
	t.Logf("journal %.1f MB, 2000 turns: whole read %v (%.1f MB allocated), first Read %v, Read after one more message %v (%.0f KB)",
		float64(b.Len())/1e6, whole, float64(wholeMem)/1e6, first, next, float64(nextMem)/1e3)
	if nextMem > wholeMem/50 {
		t.Fatalf("reading one appended message allocated %d bytes, the whole journal %d", nextMem, wholeMem)
	}
}
