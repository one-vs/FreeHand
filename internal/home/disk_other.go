//go:build !windows

package home

import (
	"errors"
	"syscall"
)

func isDiskFullOS(err error) bool { return errors.Is(err, syscall.EDQUOT) }
