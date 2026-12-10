package main

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/one-vs/freehand-go/internal/release"
)

// updateSource is where `freehand update` looks for releases; tests point it at
// a local server.
var updateSource = func() release.Source {
	return release.GitHub(release.Repo, "Freehand-cli", &http.Client{Timeout: 10 * time.Minute})
}

// updateTarget is the executable `freehand update` replaces; tests point it at a
// copy in a temporary folder.
var updateTarget = func() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// binaryName is the release file of the command for a system, as `make release`
// names it.
func binaryName(goos, goarch string) string {
	name := "freehand-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// replaceExecutable puts the verified file next in place of exe. A running
// program cannot be removed on Windows, but it can be renamed: it goes to
// exe.old, removed at the next update.
func replaceExecutable(exe, next string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(next, exe)
	}
	old := exe + ".old"
	_ = os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(next, exe); err != nil {
		_ = os.Rename(old, exe)
		return err
	}
	return nil
}

// cmdUpdate replaces this program with the latest release's build for this
// system when that release is newer, after checking it against the release's
// SHA256SUMS.
func (a *app) cmdUpdate(*args) int {
	ctx, stop := a.interruptContext()
	defer stop()
	src := updateSource()
	releases, err := src.Releases(ctx, "stable")
	if err != nil {
		a.errorf("Could not look up the latest release: %v", err)
		return 1
	}
	rel, ok := release.Latest(releases, Version, "stable")
	if !ok {
		a.printf("Freehand %s is up to date.", Version)
		return 0
	}
	name := binaryName(runtime.GOOS, runtime.GOARCH)
	binURL, sumsURL := src.AssetURL(rel, name), src.AssetURL(rel, "SHA256SUMS")
	if binURL == "" || sumsURL == "" {
		a.errorf("Freehand %s is available, but the release has no verified %s; download it from %s", rel.Version(),
			name, src.Page(rel))
		return 1
	}
	exe, err := updateTarget()
	if err != nil {
		a.errorf("Could not find this program's file: %v", err)
		return 1
	}
	a.printf("Freehand %s → %s: downloading %s", Version, rel.Version(), name)
	want, err := src.Sum(ctx, sumsURL, name, 64)
	if errors.Is(err, release.ErrNoSum) {
		err = errors.New("the release lists no SHA-256 for " + name)
	}
	next := exe + ".new"
	if err == nil {
		err = src.Download(ctx, binURL, next, 0o755, sha256.New, want)
	}
	if errors.Is(err, release.ErrMismatch) {
		err = errors.New("the download does not match the release's SHA-256")
	}
	if err == nil {
		if err = replaceExecutable(exe, next); err != nil {
			_ = os.Remove(next)
		}
	}
	if err != nil {
		a.errorf("Update failed: %v. Nothing was replaced.", err)
		return 1
	}
	a.printf("Updated %s to Freehand %s.", exe, rel.Version())
	return 0
}
