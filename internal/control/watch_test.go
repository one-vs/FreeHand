package control

import (
	"os"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

func TestATurnOfAnotherProcessIsFollowedAndSendingWaitsForIt(t *testing.T) {
	_, project := setup(t)
	s := open(t, project)
	sub, _, _, _ := s.Events.Subscribe(nil)
	defer sub.Close()
	// another process takes the session's lock and starts its turn
	l, err := home.TryLock(home.Session(s.Dir).Lock())
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(home.Session(s.Dir).Journal(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"ts": 1796700000.5, "turn": 1, "kind": "user", "text": "asked in the terminal"}` + "\n")
	_ = f.Close()
	seen := gather(t, sub, "external")
	ext := seen[len(seen)-1]
	st := ext["state"].(Event)
	if st["elsewhere"] != true || ext["done"] != false || st["since"] != 1796700000.5 {
		t.Fatalf("external %v / state elsewhere=%v since=%v", ext["done"], st["elsewhere"], st["since"])
	}
	if !strings.Contains(strings.ToLower(asText(ext["history"])), "asked in the terminal") {
		t.Fatalf("history %v", ext["history"])
	}
	if _, err := s.Send("me too", nil, "steer"); err == nil ||
		!strings.Contains(err.Error(), "another Freehand window or terminal") {
		t.Fatalf("send while elsewhere: %v", err)
	}
	_ = l.Unlock() // that turn ends
	seen = gather(t, sub, "external")
	ext = seen[len(seen)-1]
	if ext["done"] != true || ext["state"].(Event)["elsewhere"] != false {
		t.Fatalf("end: done=%v state=%v", ext["done"], ext["state"].(Event)["elsewhere"])
	}
}

func asText(v any) string {
	var b strings.Builder
	for _, e := range v.([]Event) {
		if t, ok := e["text"].(string); ok {
			b.WriteString(t)
		}
	}
	return b.String()
}
