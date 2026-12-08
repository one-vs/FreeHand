package server

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
)

func TestModelListIsShownAtOnceAndRefreshedBehindWhenOld(t *testing.T) {
	var calls atomic.Int32
	answer := []string{"first"}
	release := make(chan struct{}, 1)
	fetchModelsFn = func(*config.Doc) ([]string, error) {
		n := calls.Add(1)
		if n > 1 {
			<-release
			return []string{"second"}, nil
		}
		return answer, nil
	}
	t.Cleanup(func() {
		fetchModelsFn = fetchModels
		modelsMu.Lock()
		clear(modelsSeen)
		modelsMu.Unlock()
	})
	cfg, err := config.ParseDoc([]byte(`{"provider":"openai-chat","api_base":"http://127.0.0.1:1/v1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := modelsNow(cfg); !slices.Equal(got, []string{"first"}) || calls.Load() != 1 {
		t.Fatalf("first: %v after %d calls", got, calls.Load())
	}
	if got, _ := modelsNow(cfg); !slices.Equal(got, []string{"first"}) || calls.Load() != 1 {
		t.Fatalf("fresh list fetched again: %v after %d calls", got, calls.Load())
	}
	modelsMu.Lock()
	k := modelsKey(cfg)
	modelsSeen[k] = seenModels{time.Now().Add(-modelsFresh - time.Second), modelsSeen[k].list}
	modelsMu.Unlock()
	if got, _ := modelsNow(cfg); !slices.Equal(got, []string{"first"}) {
		t.Fatalf("old list not shown at once: %v", got)
	}
	modelsNow(cfg) // a second picker while the refresh is on its way does not start another
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		modelsMu.Lock()
		got, busy := modelsSeen[k].list, modelsWarming[k]
		modelsMu.Unlock()
		if slices.Equal(got, []string{"second"}) && !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not refreshed: %v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d fetches, want 2", calls.Load())
	}
	other, _ := config.ParseDoc([]byte(`{"provider":"openai-chat","api_base":"http://127.0.0.1:2/v1"}`))
	if modelsKey(other) == k {
		t.Fatal("another service shares the list")
	}
}
