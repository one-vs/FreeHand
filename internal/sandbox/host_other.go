//go:build !linux

package sandbox

import (
	"fmt"
	"io"
)

// ServeHost runs the sandbox host; it exists only in Linux builds.
func ServeHost(_ io.Reader, _ io.Writer, errw io.Writer) int {
	fmt.Fprintln(errw, "freehand "+HostCommand+": only available in the Linux build")
	return 2
}
