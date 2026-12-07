// Command freehand is the Freehand agent harness.
package main

import (
	"fmt"
	"os"
)

// Version is the release version.
const Version = "0.1.3"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-V") {
		fmt.Println("freehand", Version)
		return
	}
	fmt.Fprintln(os.Stderr, "freehand: command not implemented yet")
	os.Exit(2)
}
