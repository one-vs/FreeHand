package tool

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"
)

// TestBashHugeOutputMemory streams 1 GB of output through the tool and
// checks that process memory grows by less than 50 MB: the output goes to
// the file, and only its head and tail are read back.
func TestBashHugeOutputMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 1 GB")
	}
	needShell(t)
	req := request(t, `head -c 1000000000 /dev/zero | tr '\0' 'a'`)
	// The first command that blocks for a while costs a fixed ~35 MB of
	// working set on Windows regardless of output size; measure after it.
	if _, err := Bash(context.Background(), request(t, `sleep 1`)); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	rssBefore := currentRSS()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := Bash(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	rss := currentRSS() - rssBefore
	defer os.Remove(req.OutFile)
	if st, err := os.Stat(req.OutFile); err != nil || st.Size() < 1_000_000_000 {
		t.Fatalf("out file size: %v %v", st, err)
	}
	marker := len([]rune("\n…[999999999 bytes omitted here; full output: " + req.OutFile + "]…\n"))
	if r.Chars != 2*readPart+marker-len("$ "+req.Command+"\n") || !exitTail.MatchString(r.Text) || !strings.Contains(r.Text, " chars truncated; ") {
		t.Fatalf("chars %d, text tail %q", r.Chars, r.Text[max(0, len(r.Text)-200):])
	}
	growth := int64(after.Sys) - int64(before.Sys)
	t.Logf("Go Sys growth %d MB, RSS growth %d MB", growth>>20, rss>>20)
	if growth > 50<<20 || rss > 50<<20 {
		t.Fatalf("memory grew: Go Sys %d MB, RSS %d MB", growth>>20, rss>>20)
	}
}
