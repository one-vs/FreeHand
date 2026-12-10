package home

import "time"

// busyFor is how long ReadFile keeps trying to open, and WriteFile to replace,
// a file that another handle holds for a moment.
const busyFor = time.Second

// ReadFile reads a file written through WriteFile. Its open does not stand in
// the way of WriteFile replacing the file, and a moment in which the file is
// being replaced is waited out: such a refusal is never returned as if the
// file were missing or empty. Every reader of a state file goes through it.
func ReadFile(path string) ([]byte, error) {
	deadline := time.Now().Add(busyFor)
	wait := time.Millisecond
	for {
		raw, err := readShared(path)
		if err == nil || !busy(err) || time.Now().After(deadline) {
			return raw, err
		}
		time.Sleep(wait)
		wait = min(2*wait, 20*time.Millisecond)
	}
}
