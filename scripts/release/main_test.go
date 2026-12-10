package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/release"
)

// The files a release carries for the command, by system. Clients already
// installed download these names, so they do not change.
var releasedFiles = map[string]string{
	"linux/amd64":   "freehand-linux-amd64",
	"linux/arm64":   "freehand-linux-arm64",
	"darwin/amd64":  "freehand-darwin-amd64",
	"darwin/arm64":  "freehand-darwin-arm64",
	"windows/amd64": "freehand-windows-amd64.exe",
	"windows/arm64": "freehand-windows-arm64.exe",
}

// fakeBuild writes a distinct small file in place of a build.
func fakeBuild(goos, goarch, file string) error {
	return os.WriteFile(file, []byte("freehand for "+goos+"/"+goarch), 0o755)
}

// TestReleaseFilesAreTheOnesUpdateDownloads builds a release folder the way
// `make release` does, publishes it on a local stand-in for GitHub and has
// internal/release find, check and download every command file from it.
func TestReleaseFilesAreTheOnesUpdateDownloads(t *testing.T) {
	if len(release.CommandTargets) != len(releasedFiles) {
		t.Fatalf("released systems %v, want %d", release.CommandTargets, len(releasedFiles))
	}
	out := filepath.Join(t.TempDir(), "release")
	if err := run(out, release.CommandTargets, fakeBuild); err != nil {
		t.Fatal(err)
	}

	var want []string
	for _, target := range release.CommandTargets {
		goos, goarch, _ := strings.Cut(target, "/")
		name, ok := releasedFiles[target]
		if !ok {
			t.Fatalf("%s is not a released system", target)
		}
		if got := release.CommandFile(goos, goarch); got != name {
			t.Fatalf("%s: update downloads %q, the release has %q", target, got, name)
		}
		want = append(want, name)
	}
	sort.Strings(want)

	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !sameSet(got, append(append([]string{}, want...), release.CommandSums)) {
		t.Fatalf("release folder has %v, want %v and %s", got, want, release.CommandSums)
	}

	sums, err := os.ReadFile(filepath.Join(out, release.CommandSums))
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, line := range strings.Split(strings.TrimSuffix(string(sums), "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("checksum line %q", line)
		}
		listed = append(listed, fields[1])
	}
	if strings.Join(listed, ",") != strings.Join(want, ",") {
		t.Fatalf("%s lists %v, want exactly %v", release.CommandSums, listed, want)
	}

	src := serveRelease(t, "v99.0.0", out)
	ctx := context.Background()
	rels, err := src.Releases(ctx, "stable")
	if err != nil {
		t.Fatal(err)
	}
	rel, ok := release.Latest(rels, "0.0.1", "stable")
	if !ok {
		t.Fatalf("no newer release in %v", rels)
	}
	sumsURL := src.AssetURL(rel, release.CommandSums)
	if sumsURL == "" {
		t.Fatalf("the release's %s is not trusted", release.CommandSums)
	}
	for _, target := range release.CommandTargets {
		goos, goarch, _ := strings.Cut(target, "/")
		name := release.CommandFile(goos, goarch)
		binURL := src.AssetURL(rel, name)
		if binURL == "" {
			t.Fatalf("%s: the release's %s is not trusted", target, name)
		}
		sum, err := src.Sum(ctx, sumsURL, name, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		file := filepath.Join(t.TempDir(), "freehand")
		if err := src.Download(ctx, binURL, file, 0o755, sha256.New, sum); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b, _ := os.ReadFile(file); string(b) != "freehand for "+target {
			t.Fatalf("%s: downloaded %q", name, b)
		}
	}
}

func sameSet(a, b []string) bool {
	a, b = append([]string{}, a...), append([]string{}, b...)
	sort.Strings(a)
	sort.Strings(b)
	return strings.Join(a, ",") == strings.Join(b, ",")
}

// serveRelease serves dir as the assets of release tag of repository o/r, at
// the paths GitHub uses, on a loopback server.
func serveRelease(t *testing.T, tag, dir string) release.Source {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := "/o/r/releases/download/" + tag + "/"
		switch {
		case r.URL.Path == "/repos/o/r/releases/latest":
			entries, err := os.ReadDir(dir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			rel := release.Release{TagName: tag}
			for _, e := range entries {
				rel.Assets = append(rel.Assets, release.Asset{Name: e.Name(), URL: srv.URL + prefix + e.Name()})
			}
			_ = json.NewEncoder(w).Encode(rel)
		case strings.HasPrefix(r.URL.Path, prefix):
			name := strings.TrimPrefix(r.URL.Path, prefix)
			if name == "" || strings.ContainsAny(name, `/\`) {
				http.NotFound(w, r)
				return
			}
			http.ServeFile(w, r, filepath.Join(dir, name))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return release.Source{API: srv.URL + "/repos/o/r/releases", Downloads: srv.URL + "/o/r/releases/download/",
		Pages: srv.URL + "/o/r/releases/tag/", UserAgent: "test", Client: srv.Client()}
}
