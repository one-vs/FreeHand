package desktop

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub serves a releases API and its downloads: nothing reaches GitHub.
type fakeGitHub struct {
	*httptest.Server
	releases  []Release
	files     map[string][]byte // path → body
	latest404 bool
	hits      atomic.Int64
	gate      chan struct{} // when set, the API waits for it
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{files: map[string][]byte{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r/releases/latest":
			f.hits.Add(1)
			if f.gate != nil {
				<-f.gate
			}
			if f.latest404 {
				http.NotFound(w, r)
				return
			}
			for _, rel := range f.releases {
				if !rel.Draft && !rel.Prerelease {
					_ = json.NewEncoder(w).Encode(rel)
					return
				}
			}
			http.NotFound(w, r)
		case r.URL.Path == "/repos/o/r/releases":
			f.hits.Add(1)
			if f.gate != nil {
				<-f.gate
			}
			if r.URL.Query().Get("per_page") != "100" {
				http.Error(w, "per_page", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(f.releases)
		default:
			if body, ok := f.files[r.URL.Path]; ok {
				_, _ = w.Write(body)
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// publish adds a release with an installer (and its SHA-512 unless sum is set).
func (f *fakeGitHub) publish(tag string, pre bool, installer []byte, sum string) {
	version := strings.TrimPrefix(tag, "v")
	name := InstallerName(version, "windows", "amd64", "")
	if sum == "" {
		h := sha512.Sum512(installer)
		sum = hex.EncodeToString(h[:])
	}
	base := "/o/r/releases/download/" + tag + "/"
	f.files[base+name] = installer
	f.files[base+SumsName] = []byte(fmt.Sprintf("%s  other.zip\n%s  %s\n", strings.Repeat("0", 128), sum, name))
	f.releases = append(f.releases, Release{TagName: tag, Prerelease: pre, Assets: []Asset{
		{Name: name, URL: f.URL + base + name}, {Name: SumsName, URL: f.URL + base + SumsName}}})
}

type fakeApp struct {
	mu        sync.Mutex
	asked     []string
	answers   []int
	opened    []string
	installed []string
	busy      bool
}

func (a *fakeApp) updater(f *fakeGitHub, t *testing.T, channel string) *Updater {
	u := NewUpdater("o/r", "0.1.3", channel, "windows", "amd64", "", t.TempDir())
	u.API = f.URL + "/repos/o/r/releases"
	u.Downloads = f.URL + "/o/r/releases/download/"
	u.Pages = f.URL + "/o/r/releases/tag/"
	u.Client = f.Client()
	u.Ask = func(title, detail string, buttons ...string) int {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.asked = append(a.asked, title)
		if len(a.answers) == 0 {
			return len(buttons) - 1
		}
		n := a.answers[0]
		a.answers = a.answers[1:]
		return n
	}
	u.Open = func(url string) error { a.opened = append(a.opened, url); return nil }
	u.Busy = func() (bool, error) { return a.busy, nil }
	u.Install = func(file string) error { a.installed = append(a.installed, file); return nil }
	return u
}

func TestUpdateDownloadsVerifiesAndInstallsWhenIdle(t *testing.T) {
	f := newFakeGitHub(t)
	f.publish("v0.1.4", false, []byte("installer 0.1.4"), "")
	f.publish("v0.2.0", false, []byte("installer 0.2.0"), "")
	app := &fakeApp{answers: []int{0, 1}, busy: true}
	u := app.updater(f, t, "stable")
	// the API's /latest is the first stable one in this fake: publish order puts 0.1.4 first
	f.releases[0], f.releases[1] = f.releases[1], f.releases[0]
	if msg := u.Check(context.Background()); msg != "Update downloaded. Check for updates again when ready to install." {
		t.Fatalf("%q", msg)
	}
	if len(app.asked) != 2 || app.asked[0] != "Freehand 0.2.0 is available" || app.asked[1] != "Freehand 0.2.0 is ready" {
		t.Fatalf("%v", app.asked)
	}
	// busy: the installer does not run
	app.answers = []int{0}
	if msg := u.Check(context.Background()); !strings.HasPrefix(msg, "Finish running tasks") || len(app.installed) != 0 {
		t.Fatalf("%q %v", msg, app.installed)
	}
	// idle: it does, with the verified file
	app.busy, app.answers = false, []int{0}
	if msg := u.Check(context.Background()); msg != "Restarting to install the update." || len(app.installed) != 1 {
		t.Fatalf("%q %v", msg, app.installed)
	}
	got, err := os.ReadFile(app.installed[0])
	if err != nil || string(got) != "installer 0.2.0" {
		t.Fatalf("%q %v", got, err)
	}
	if f.hits.Load() != 1 {
		t.Fatalf("the API was asked %d times", f.hits.Load())
	}
}

func TestUpdateRefusesAFileThatDoesNotMatchItsSHA512(t *testing.T) {
	f := newFakeGitHub(t)
	f.publish("v0.2.0", false, []byte("tampered"), strings.Repeat("ab", 64))
	app := &fakeApp{answers: []int{0, 1}}
	u := app.updater(f, t, "stable")
	msg := u.Check(context.Background())
	if msg != "Update postponed." || len(app.installed) != 0 || u.readyUpdate() != nil {
		t.Fatalf("%q %v", msg, app.installed)
	}
	if len(app.asked) != 2 || app.asked[1] != "Freehand 0.2.0 is available" {
		t.Fatalf("no manual offer: %v", app.asked)
	}
	entries, _ := os.ReadDir(u.Dir + "/v0.2.0")
	if len(entries) != 0 {
		t.Fatalf("the refused download was kept: %v", entries)
	}
}

func TestUpdateChannelsAndManualPackages(t *testing.T) {
	f := newFakeGitHub(t)
	f.publish("v0.1.4", false, []byte("stable"), "")
	f.publish("v0.2.0-beta.1", true, []byte("beta"), "")
	app := &fakeApp{}
	if msg := app.updater(f, t, "").Check(context.Background()); !strings.Contains(msg, "not development builds") {
		t.Fatalf("%q", msg)
	}
	app.answers = []int{1}
	u := app.updater(f, t, "preview")
	if msg := u.Check(context.Background()); msg != "Update postponed." || app.asked[0] != "Freehand 0.2.0-beta.1 is available" {
		t.Fatalf("%q %v", msg, app.asked)
	}
	// an unsigned Mac build is pointed at the release page
	app.asked, app.answers = nil, []int{0}
	mac := app.updater(f, t, "stable")
	mac.GOOS, mac.GOARCH = "darwin", "arm64"
	if msg := mac.Check(context.Background()); !strings.HasPrefix(msg, "Opened the official download") ||
		len(app.opened) != 1 || app.opened[0] != f.URL+"/o/r/releases/tag/v0.1.4" {
		t.Fatalf("%q %v", msg, app.opened)
	}
	f.latest404 = true
	if msg := app.updater(f, t, "stable").Check(context.Background()); msg != "You're up to date on the stable channel." {
		t.Fatalf("%q", msg)
	}
}

func TestOneCheckAtATime(t *testing.T) {
	f := newFakeGitHub(t)
	f.gate = make(chan struct{})
	f.latest404 = true
	app := &fakeApp{}
	u := app.updater(f, t, "stable")
	var wg sync.WaitGroup
	msgs := make([]string, 3)
	for i := range msgs {
		wg.Add(1)
		go func() { defer wg.Done(); msgs[i] = u.Check(context.Background()) }()
	}
	time.Sleep(200 * time.Millisecond)
	close(f.gate)
	wg.Wait()
	if f.hits.Load() != 1 {
		t.Fatalf("%d checks ran", f.hits.Load())
	}
	for _, m := range msgs {
		if m != "You're up to date on the stable channel." {
			t.Fatalf("%v", msgs)
		}
	}
}

func TestUpdateIgnoresAssetsFromElsewhereAndFailedChecks(t *testing.T) {
	f := newFakeGitHub(t)
	f.publish("v0.2.0", false, []byte("x"), "")
	f.releases[0].Assets[0].URL = "https://example.com/Freehand.exe"
	app := &fakeApp{answers: []int{1}}
	u := app.updater(f, t, "stable")
	if msg := u.Check(context.Background()); msg != "Update postponed." || len(app.asked) != 1 {
		t.Fatalf("%q %v", msg, app.asked)
	}
	u.API, u.Channel = f.URL+"/nothing", "preview"
	if msg := u.Check(context.Background()); !strings.HasPrefix(msg, "Update check failed") {
		t.Fatalf("%q", msg)
	}
}

func TestLatestRelease(t *testing.T) {
	rs := []Release{{TagName: "v0.1.2"}, {TagName: "v0.1.10"}, {TagName: "v0.2.0-rc.1", Prerelease: true},
		{TagName: "v0.2.0-rc.2"}, {TagName: "v9.0.0", Draft: true}, {TagName: "0.3.0"}, {TagName: "v01.0.0"}}
	if r, ok := Latest(rs, "0.1.3", "stable"); !ok || r.TagName != "v0.1.10" {
		t.Fatalf("stable: %v", r)
	}
	if r, ok := Latest(rs, "0.1.3", "preview"); !ok || r.TagName != "v0.2.0-rc.2" {
		t.Fatalf("preview: %v", r)
	}
	if _, ok := Latest(rs, "0.2.0", "preview"); ok {
		t.Fatal("a prerelease of the running version is not newer")
	}
	if _, ok := Latest(rs, "dev", "stable"); ok {
		t.Fatal("no version, no update")
	}
}
