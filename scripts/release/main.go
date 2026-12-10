// Command release builds the freehand command for every released system into
// one folder and writes SHA256SUMS for exactly those files next to them, under
// the names `freehand update` downloads (internal/release). It publishes
// nothing.
//
//	go run ./scripts/release [-o dist/release] [-targets linux/amd64,...]
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/one-vs/freehand-go/internal/release"
)

func main() {
	out := flag.String("o", filepath.Join("dist", "release"), "output folder (emptied first)")
	targets := flag.String("targets", strings.Join(release.CommandTargets, ","), "comma-separated GOOS/GOARCH pairs")
	flag.Parse()
	if err := run(*out, strings.Split(*targets, ","), goBuild); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

// goBuild builds ./cmd/freehand for goos/goarch into file, without cgo.
func goBuild(goos, goarch, file string) error {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", file, "./cmd/freehand")
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func run(out string, targets []string, build func(goos, goarch, file string) error) error {
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	var files []string
	for _, t := range targets {
		goos, goarch, ok := strings.Cut(strings.TrimSpace(t), "/")
		if !ok || goos == "" || goarch == "" {
			return fmt.Errorf("target %q: want GOOS/GOARCH", t)
		}
		name := release.CommandFile(goos, goarch)
		fmt.Println("build", name)
		if err := build(goos, goarch, filepath.Join(out, name)); err != nil {
			return fmt.Errorf("%s: %v", name, err)
		}
		files = append(files, name)
	}
	sort.Strings(files)
	var sums strings.Builder
	for _, name := range files {
		sum, err := sha256File(filepath.Join(out, name))
		if err != nil {
			return err
		}
		fmt.Fprintf(&sums, "%s  %s\n", sum, name) // the format sha256sum -c reads
	}
	if err := os.WriteFile(filepath.Join(out, release.CommandSums), []byte(sums.String()), 0o644); err != nil {
		return err
	}
	fmt.Print(sums.String())
	return nil
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
