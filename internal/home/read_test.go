package home

import (
	"bytes"
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// TestAFileBeingReplacedIsNeverReadAsMissing: while WriteFile replaces a file
// over and over, readers through ReadFile always get one of the whole
// contents, never an error, and the writer's replacements all succeed.
func TestAFileBeingReplacedIsNeverReadAsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	contents := [][]byte{bytes.Repeat([]byte("a"), 3000), bytes.Repeat([]byte("b"), 5000)}
	if err := WriteFile(path, contents[0], ModeFile); err != nil {
		t.Fatal(err)
	}
	var (
		done             atomic.Bool
		missing, failed  atomic.Int64
		other, readCount atomic.Int64
		firstErr         atomic.Value
		wg               sync.WaitGroup
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				raw, err := ReadFile(path)
				readCount.Add(1)
				switch {
				case errors.Is(err, fs.ErrNotExist):
					missing.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
				case err != nil:
					failed.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
				case !bytes.Equal(raw, contents[0]) && !bytes.Equal(raw, contents[1]):
					other.Add(1)
				}
			}
		}()
	}
	var writeErrs int
	var writeErr error
	for i := range 500 {
		if err := WriteFile(path, contents[i%2], ModeFile); err != nil {
			writeErrs++
			writeErr = err
		}
	}
	done.Store(true)
	wg.Wait()
	if missing.Load()+failed.Load()+other.Load() > 0 || writeErrs > 0 {
		t.Fatalf("%d reads: %d as missing, %d failed, %d other content (first: %v); %d of 500 writes failed (last: %v)",
			readCount.Load(), missing.Load(), failed.Load(), other.Load(), firstErr.Load(), writeErrs, writeErr)
	}
}
