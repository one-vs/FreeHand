package home

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Modes for files written under the home directory.
const (
	ModeFile   os.FileMode = 0o644
	ModeSecret os.FileMode = 0o600
	ModeDir    os.FileMode = 0o755
)

// WriteFile replaces path with data atomically: the bytes go to a temporary file in
// the same directory, which is synced, given perm and renamed over path. A reader
// sees either the old file or the new one, never a partial write, even if the
// process dies mid-way. Missing parent directories are created.
// A full disk fails it with a *DiskFullError (errors.Is ErrDiskFull) and leaves
// the previous file as it was.
func WriteFile(path string, data []byte, perm os.FileMode) (err error) {
	defer func() { err = asDiskFull(path, err) }()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, ModeDir); err != nil {
		return err
	}
	var suffix [3]byte
	_, _ = rand.Read(suffix[:])
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", filepath.Base(path), os.Getpid(), hex.EncodeToString(suffix[:])))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	var dst io.Writer = f
	if FaultWriter != nil {
		dst = FaultWriter(path, f)
	}
	if _, err = dst.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// The open mode is filtered by the umask; the requested mode is applied explicitly.
	if err = os.Chmod(tmp, perm); err != nil {
		return err
	}
	deadline := time.Now().Add(busyFor)
	for wait := time.Millisecond; ; wait = min(2*wait, 20*time.Millisecond) {
		// another handle on path (not opened through ReadFile) refuses the
		// replacement only while it is open
		if err = replace(tmp, path); err == nil || !replaceBusy(err) || time.Now().After(deadline) {
			break
		}
		time.Sleep(wait)
	}
	if err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// WriteSecret writes a file that holds credentials: atomically and with mode 0600.
func WriteSecret(path string, data []byte) error { return WriteFile(path, data, ModeSecret) }

// WriteJSON lays out raw as the files under the home directory are laid out (see
// FormatJSON with non-ASCII characters kept), writes it atomically and returns the
// exact bytes written, so callers can hash what is on disk.
func WriteJSON(path string, raw []byte, perm os.FileMode) ([]byte, error) {
	out, err := FormatJSON(raw, false)
	if err != nil {
		return nil, err
	}
	return out, WriteFile(path, out, perm)
}
