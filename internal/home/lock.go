package home

import (
	"errors"
	"os"
	"path/filepath"
)

// ErrLocked is returned by TryLock when another process holds the lock.
var ErrLocked = errors.New("home: file is locked by another process")

// FileLock is an advisory lock on a file (exclusive unless taken by SharedLock), held across processes
// (flock on unix, LockFileEx on Windows). The lock file is created if missing and
// is never removed. A FileLock is not reentrant and must not be shared between
// goroutines that each expect to own it.
type FileLock struct {
	f *os.File
}

func openLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), ModeDir); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, ModeFile)
}

// Lock blocks until it holds the exclusive lock on path.
func Lock(path string) (*FileLock, error) { return acquire(path, true, true) }

// LockExisting blocks until it holds the exclusive lock on path, without
// creating path's folder: it fails when that folder is missing.
func LockExisting(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, ModeFile)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, true, true); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileLock{f: f}, nil
}

// TryLock takes the exclusive lock on path without waiting; it returns ErrLocked
// when another holder has it.
func TryLock(path string) (*FileLock, error) { return acquire(path, false, true) }

// SharedLock blocks until it holds a shared lock on path: any number of
// shared holders at once, none while the exclusive lock is held.
func SharedLock(path string) (*FileLock, error) { return acquire(path, true, false) }

func acquire(path string, wait, exclusive bool) (*FileLock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, wait, exclusive); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileLock{f: f}, nil
}

// Unlock releases the lock. Calling it more than once is harmless.
func (l *FileLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := unlockFile(l.f)
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	l.f = nil
	return err
}

// WithSharedLock runs fn while holding a shared lock on path.
func WithSharedLock(path string, fn func() error) error {
	l, err := SharedLock(path)
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	return fn()
}

// WithLock runs fn while holding the exclusive lock on path.
func WithLock(path string, fn func() error) error {
	l, err := Lock(path)
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	return fn()
}
