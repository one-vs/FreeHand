// Command freehand-desktop is Freehand's desktop app: the browser interface
// in a window of its own, with its server running in the same process.
package main

import (
	"os"

	"github.com/one-vs/freehand-go/internal/desktop"
)

func main() { os.Exit(desktop.Run()) }
