package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLatestPicksTheNewestReleaseTheChannelTakes(t *testing.T) {
	rs := []Release{{TagName: "v0.1.2"}, {TagName: "v0.1.10"}, {TagName: "v0.2.0-rc.1", Prerelease: true},
		{TagName: "v0.2.0-rc.2", Prerelease: true}, {TagName: "v9.0.0", Draft: true}, {TagName: "0.3.0"}}
	if r, ok := Latest(rs, "0.1.3", "stable"); !ok || r.TagName != "v0.1.10" {
		t.Fatalf("stable: %v %v", r, ok)
	}
	if r, ok := Latest(rs, "0.1.3", "preview"); !ok || r.TagName != "v0.2.0-rc.2" {
		t.Fatalf("preview: %v %v", r, ok)
	}
	if _, ok := Latest(rs, "0.1.10", "stable"); ok {
		t.Fatal("the same version is not newer")
	}
	if _, ok := Latest(rs, "dev", "stable"); ok {
		t.Fatal("a version that is not semver moves nowhere")
	}
}

// fakeGitHub serves one release of repo o/r at /repos/o/r/releases/latest and its
// files under /o/r/releases/download/<tag>/.
func fakeGitHub(t *testing.T, tag string, files map[string]string) (*httptest.Server, Source) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r/releases/latest":
			var assets []string
			for name := range files {
				assets = append(assets, `{"name":"`+name+`","browser_download_url":"`+srv.URL+"/o/r/releases/download/"+
					tag+"/"+name+`"}`)
			}
			_, _ = w.Write([]byte(`{"tag_name":"` + tag + `","assets":[` + strings.Join(assets, ",") + `]}`))
		case strings.HasPrefix(r.URL.Path, "/o/r/releases/download/"+tag+"/"):
			body, ok := files[strings.TrimPrefix(r.URL.Path, "/o/r/releases/download/"+tag+"/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, Source{API: srv.URL + "/repos/o/r/releases", Downloads: srv.URL + "/o/r/releases/download/",
		Pages: srv.URL + "/o/r/releases/tag/", UserAgent: "test", Client: srv.Client()}
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestReleaseDownloadIsKeptOnlyWhenItMatchesItsSum(t *testing.T) {
	_, src := fakeGitHub(t, "v0.2.0", map[string]string{"bin": "new build", "SHA256SUMS": sha("new build") + "  bin\n" +
		sha("other") + "  wrong\n"})
	ctx := context.Background()
	rs, err := src.Releases(ctx, "stable")
	if err != nil || len(rs) != 1 || rs[0].Version() != "0.2.0" {
		t.Fatalf("releases %v %v", rs, err)
	}
	addr := src.AssetURL(rs[0], "bin")
	if addr == "" || src.AssetURL(rs[0], "missing") != "" {
		t.Fatalf("asset url %q", addr)
	}
	want, err := src.Sum(ctx, src.AssetURL(rs[0], "SHA256SUMS"), "bin", 64)
	if err != nil || want != sha("new build") {
		t.Fatalf("sum %q %v", want, err)
	}
	if _, err := src.Sum(ctx, src.AssetURL(rs[0], "SHA256SUMS"), "nothing", 64); !errors.Is(err, ErrNoSum) {
		t.Fatalf("missing sum: %v", err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "out")
	if err := src.Download(ctx, addr, file, 0o755, sha256.New, sha("something else")); !errors.Is(err, ErrMismatch) {
		t.Fatalf("mismatch: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("a rejected download left %v", left)
	}
	if err := src.Download(ctx, addr, file, 0o755, sha256.New, want); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(file); string(b) != "new build" {
		t.Fatalf("downloaded %q", b)
	}
}

func TestReleaseAssetElsewhereIsNotTrusted(t *testing.T) {
	src := GitHub("o/r", "test", nil)
	rel := Release{TagName: "v1.0.0", Assets: []Asset{{Name: "bin", URL: "https://evil.example/bin"}}}
	if got := src.AssetURL(rel, "bin"); got != "" {
		t.Fatalf("an asset outside the repository's downloads was accepted: %q", got)
	}
	if src.Page(rel) != "https://github.com/o/r/releases/tag/v1.0.0" {
		t.Fatal(src.Page(rel))
	}
}

func TestReleaseLookupFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	src := Source{API: srv.URL + "/repos/o/r/releases", Client: srv.Client()}
	if _, err := src.Releases(context.Background(), "stable"); err == nil {
		t.Fatal("a 500 was taken for no release")
	}
}
