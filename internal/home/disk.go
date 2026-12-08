package home

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// ErrDiskFull is what a write fails with when the disk has no room left.
var ErrDiskFull = errors.New("the disk is full")

// DiskFullError names the file a full disk kept from being written.
type DiskFullError struct {
	Path string
	Err  error
}

func (e *DiskFullError) Error() string {
	return fmt.Sprintf("the disk is full: %s was not written (the previous copy is kept). "+
		"Free some space (`freehand gc` removes old trash, traces and command output) and try again", e.Path)
}

func (e *DiskFullError) Unwrap() []error { return []error{ErrDiskFull, e.Err} }

// FaultWriter, when set, wraps the writer of every file WriteFile writes; tests
// use it to make a write fail as on a full disk without filling one.
var FaultWriter func(path string, w io.Writer) io.Writer

// diskFull reports whether err says the disk (or the quota) has no room.
func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrDiskFull) || isDiskFullOS(err)
}

// asDiskFull turns a full-disk error into a DiskFullError for path.
func asDiskFull(path string, err error) error {
	var df *DiskFullError
	if err == nil || errors.As(err, &df) || !diskFull(err) {
		return err
	}
	return &DiskFullError{Path: path, Err: err}
}
