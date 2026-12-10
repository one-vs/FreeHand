package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/release"
)

// fakeReleases serves the latest release of o/r (tag, with files) the way
// GitHub does; status other than 200 answers every lookup with it.
func fakeReleases(t *testing.T, tag string, files map[string]string, status int) release.Source {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := "/o/r/releases/download/" + tag + "/"
		switch {
		case r.URL.Path == "/repos/o/r/releases/latest" && status != http.StatusOK:
			w.WriteHeader(status)
		case r.URL.Path == "/repos/o/r/releases/latest":
			var assets []string
			for name := range files {
				assets = append(assets, `{"name":"`+name+`","browser_download_url":"`+srv.URL+prefix+name+`"}`)
			}
			_, _ = w.Write([]byte(`{"tag_name":"` + tag + `","assets":[` + strings.Join(assets, ",") + `]}`))
		case strings.HasPrefix(r.URL.Path, prefix):
			body, ok := files[strings.TrimPrefix(r.URL.Path, prefix)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return release.Source{API: srv.URL + "/repos/o/r/releases", Downloads: srv.URL + "/o/r/releases/download/",
		Pages: srv.URL + "/o/r/releases/tag/", UserAgent: "test", Client: srv.Client()}
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// updateIn runs `freehand update` against src with a stand-in executable
// holding "old build"; it returns the result and the stand-in's path.
func updateIn(t *testing.T, src release.Source) (int, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, release.CommandFile(runtime.GOOS, runtime.GOARCH))
	if err := os.WriteFile(exe, []byte("old build"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldSource, oldTarget := updateSource, updateTarget
	updateSource = func() release.Source { return src }
	updateTarget = func() (string, error) { return exe, nil }
	t.Cleanup(func() { updateSource, updateTarget = oldSource, oldTarget })
	e := newEnv(t)
	rc, out, errs := e.run(t, "", "update")
	return rc, out, errs, exe
}

func content(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// leftovers is what update left beside exe besides exe itself (and, on
// Windows, the renamed running program).
func leftovers(t *testing.T, exe string) []string {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Dir(exe))
	var out []string
	for _, e := range ents {
		if e.Name() != filepath.Base(exe) && e.Name() != filepath.Base(exe)+".old" {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestUpdateCommandReplacesTheProgramWithAVerifiedNewerBuild(t *testing.T) {
	name := release.CommandFile(runtime.GOOS, runtime.GOARCH)
	src := fakeReleases(t, "v99.0.0", map[string]string{name: "new build",
		"SHA256SUMS": sha256Hex("something else") + "  freehand-plan9-mips\n" + sha256Hex("new build") + "  " + name + "\n"},
		http.StatusOK)
	rc, out, errs, exe := updateIn(t, src)
	if rc != 0 || !strings.Contains(out, "Freehand "+Version+" → 99.0.0") || !strings.Contains(out, "Updated "+exe+" to Freehand 99.0.0.") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	if got := content(t, exe); got != "new build" {
		t.Fatalf("the program is %q", got)
	}
	if l := leftovers(t, exe); len(l) != 0 {
		t.Fatalf("left behind %v", l)
	}
	if runtime.GOOS == "windows" {
		if got := content(t, exe+".old"); got != "old build" {
			t.Fatalf("the running program was not kept aside: %q", got)
		}
	}
}

func TestUpdateCommandLeavesTheProgramAloneWhenItShould(t *testing.T) {
	name := release.CommandFile(runtime.GOOS, runtime.GOARCH)
	sums := sha256Hex("new build") + "  " + name + "\n"
	for _, c := range []struct {
		what   string
		src    release.Source
		rc     int
		output string
	}{
		{"the same version", fakeReleases(t, "v"+Version, map[string]string{name: "new build", "SHA256SUMS": sums}, 200),
			0, "Freehand " + Version + " is up to date."},
		{"no release yet", fakeReleases(t, "v99.0.0", nil, http.StatusNotFound), 0, "is up to date."},
		{"a wrong checksum", fakeReleases(t, "v99.0.0", map[string]string{name: "tampered build", "SHA256SUMS": sums}, 200),
			1, "Update failed: the download does not match the release's SHA-256. Nothing was replaced."},
		{"no checksum for this file", fakeReleases(t, "v99.0.0", map[string]string{name: "new build",
			"SHA256SUMS": sha256Hex("x") + "  other\n"}, 200), 1, "the release lists no SHA-256 for " + name},
		{"no build for this system", fakeReleases(t, "v99.0.0", map[string]string{"freehand-plan9-mips": "x",
			"SHA256SUMS": sums}, 200), 1, "the release has no verified " + name + "; download it from "},
		{"no checksum list", fakeReleases(t, "v99.0.0", map[string]string{name: "new build"}, 200), 1, "no verified " + name},
		{"the lookup failing", fakeReleases(t, "v99.0.0", nil, http.StatusInternalServerError), 1,
			"Could not look up the latest release: release discovery failed: 500"},
	} {
		rc, out, errs, exe := updateIn(t, c.src)
		if rc != c.rc || !strings.Contains(out+errs, c.output) {
			t.Errorf("%s: rc=%d out=%q err=%q", c.what, rc, out, errs)
		}
		if got := content(t, exe); got != "old build" {
			t.Errorf("%s: the program was replaced with %q", c.what, got)
		}
		if l := leftovers(t, exe); len(l) != 0 {
			t.Errorf("%s: left behind %v", c.what, l)
		}
	}
}

func TestUpdateCommandAsksGitHubOnlyOutsideTests(t *testing.T) {
	src := updateSource()
	if src.API != "https://api.github.com/repos/"+release.Repo+"/releases" ||
		src.Downloads != "https://github.com/"+release.Repo+"/releases/download/" {
		t.Fatalf("default source %+v", src)
	}
}
