package desktop

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/release"
)

// Repo is where releases are published (owner/name).
var Repo = release.Repo

// Channel is the update channel of this build: "stable" (latest release only),
// "preview" (prereleases too) or "" (a development build: no updates).
var Channel = ""

// SumsName is the release asset that lists every artifact's SHA-512.
const SumsName = "SHA512SUMS"

// Release is a GitHub release, as far as updates go.
type Release = release.Release

// Asset is a file of a release.
type Asset = release.Asset

// Latest is the newest release above current on channel: no drafts, tags
// "v<semver>", and on "stable" no prereleases.
func Latest(releases []Release, current, channel string) (Release, bool) {
	return release.Latest(releases, current, channel)
}

// Updater checks GitHub Releases for a newer build, downloads its installer,
// verifies it against the release's SHA-512 list, and installs it only when
// nothing is running.
type Updater struct {
	// API is the releases endpoint (https://api.github.com/repos/<repo>/releases);
	// Downloads the prefix every artifact must be at
	// (https://github.com/<repo>/releases/download/) and Pages the release
	// pages (https://github.com/<repo>/releases/tag/).
	API, Downloads, Pages string
	Current, Channel      string
	// GOOS, GOARCH and Package (for Linux: "AppImage", "deb", "rpm" or "")
	// choose the installer.
	GOOS, GOARCH, Package string
	// Dir is where downloads go.
	Dir    string
	Client *http.Client

	// Ask shows a question and returns the index of the chosen button.
	Ask func(title, detail string, buttons ...string) int
	// Open shows a page in the browser.
	Open func(url string) error
	// Busy reports whether turns or terminals are running.
	Busy func() (bool, error)
	// SaveDrafts keeps what the page has not sent before it goes.
	SaveDrafts func() error
	// Install starts a verified installer (or puts it in place) and ends the app.
	Install func(file string) error

	mu      sync.Mutex
	pending chan struct{}
	result  string
	ready   *ready
}

type ready struct {
	release Release
	file    string
}

// NewUpdater is the updater of this build for repo.
func NewUpdater(repo, current, channel, goos, goarch, pkg, dir string) *Updater {
	return &Updater{API: "https://api.github.com/repos/" + repo + "/releases",
		Downloads: "https://github.com/" + repo + "/releases/download/",
		Pages:     "https://github.com/" + repo + "/releases/tag/",
		Current:   current, Channel: channel, GOOS: goos, GOARCH: goarch, Package: pkg, Dir: dir,
		Client: &http.Client{Timeout: 10 * time.Minute}}
}

// Check runs one check (and install) and returns what to tell the person. A
// check asked for while one runs gets that one's answer.
func (u *Updater) Check(ctx context.Context) string {
	u.mu.Lock()
	if u.pending != nil {
		wait := u.pending
		u.mu.Unlock()
		<-wait
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.result
	}
	done := make(chan struct{})
	u.pending = done
	u.mu.Unlock()

	msg, err := u.check(ctx)
	if err != nil {
		msg = "Update check failed. Check your connection and try again; no update was installed."
	}
	u.mu.Lock()
	u.result, u.pending = msg, nil
	u.mu.Unlock()
	close(done)
	return msg
}

func (u *Updater) check(ctx context.Context) (string, error) {
	if u.Channel != "stable" && u.Channel != "preview" {
		return "Updates are available in installed releases, not development builds.", nil
	}
	if r := u.readyUpdate(); r != nil {
		return u.install(*r), nil
	}
	releases, err := u.releases(ctx)
	if err != nil {
		return "", err
	}
	rel, ok := Latest(releases, u.Current, u.Channel)
	if !ok {
		return fmt.Sprintf("You're up to date on the %s channel.", u.Channel), nil
	}
	name := InstallerName(rel.Version(), u.GOOS, u.GOARCH, u.Package)
	if name == "" {
		reason := "This package cannot install updates in place."
		if u.GOOS == "darwin" {
			reason = "This Mac build cannot install updates in place: a Developer ID signature is required."
		}
		return u.manual(rel, reason), nil
	}
	installer, sums := u.asset(rel, name), u.asset(rel, SumsName)
	if installer == "" || sums == "" {
		return u.manual(rel, "No verified installer for this computer was found in the release."), nil
	}
	if u.Ask(fmt.Sprintf("Freehand %s is available", rel.Version()),
		"Download the update? You will be asked again before restarting to install.", "Download", "Later") != 0 {
		return "Update postponed.", nil
	}
	file, err := u.download(ctx, rel, name, installer, sums)
	if err != nil {
		return u.manual(rel, "Automatic update failed: "+err.Error()+". No update was installed."), nil
	}
	r := ready{release: rel, file: file}
	u.mu.Lock()
	u.ready = &r
	u.mu.Unlock()
	return u.install(r), nil
}

func (u *Updater) readyUpdate() *ready {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.ready
}

// source is where the updater looks releases up and downloads them from.
func (u *Updater) source() release.Source {
	return release.Source{API: u.API, Downloads: u.Downloads, Pages: u.Pages, UserAgent: "Freehand-desktop",
		Client: u.Client}
}

func (u *Updater) releases(ctx context.Context) ([]Release, error) {
	return u.source().Releases(ctx, u.Channel)
}

// asset is the address of the release's file name, when it is where the
// release's files are published.
func (u *Updater) asset(rel Release, name string) string { return u.source().AssetURL(rel, name) }

func (u *Updater) manual(rel Release, reason string) string {
	name := InstallerName(rel.Version(), u.GOOS, u.GOARCH, "")
	if u.GOOS == "linux" {
		name = InstallerName(rel.Version(), u.GOOS, u.GOARCH, u.Package)
	}
	target := u.Pages + rel.TagName
	detail := reason + "\nNo matching installer was found. Open the release page to review supported platforms."
	button := "Open release page"
	if a := u.asset(rel, name); name != "" && a != "" {
		target, button = a, "Open installer download"
		detail = reason + "\nDownload the installer for this computer, then install it manually."
	}
	if u.Ask(fmt.Sprintf("Freehand %s is available", rel.Version()), detail, button, "Later") != 0 {
		return "Update postponed."
	}
	if u.Open != nil {
		_ = u.Open(target)
	}
	return "Opened the official download. Finish tasks and close Freehand before replacing the app."
}

// download fetches the installer and keeps it only when its SHA-512 is the one
// the release lists.
func (u *Updater) download(ctx context.Context, rel Release, name, installer, sums string) (string, error) {
	src := u.source()
	want, err := src.Sum(ctx, sums, name, 128)
	if errors.Is(err, release.ErrNoSum) {
		err = errors.New("the release lists no SHA-512 for this installer")
	}
	if err != nil {
		return "", err
	}
	file := filepath.Join(u.Dir, rel.TagName, name)
	err = src.Download(ctx, installer, file, 0o700, sha512.New, want)
	if errors.Is(err, release.ErrMismatch) {
		err = errors.New("the download does not match the release's SHA-512")
	}
	if err != nil {
		return "", err
	}
	return file, nil
}

func (u *Updater) install(r ready) string {
	if u.Ask(fmt.Sprintf("Freehand %s is ready", r.release.Version()),
		"Installation waits until tasks and integrated terminals are finished.", "Restart and install", "Later") != 0 {
		return "Update downloaded. Check for updates again when ready to install."
	}
	busy, err := u.Busy()
	if err != nil || busy {
		return "Finish running tasks and close integrated terminals before installing."
	}
	if u.SaveDrafts != nil {
		if err := u.SaveDrafts(); err != nil {
			return "Installation could not start: the page's drafts could not be saved. Try again."
		}
	}
	if err := u.Install(r.file); err != nil {
		return "Installation could not start. Your update is kept; check Service Health and try again."
	}
	return "Restarting to install the update."
}

// InstallerName is the release file that updates this build in place; "" when
// it has to be replaced by hand (unsigned Mac builds, deb and rpm).
func InstallerName(version, goos, goarch, pkg string) string {
	switch {
	case goos == "windows" && (goarch == "amd64" || goarch == "arm64"):
		return fmt.Sprintf("Freehand-%s-windows-%s-installer.exe", version, goarch)
	case goos == "linux" && goarch == "amd64" && pkg == "AppImage":
		return fmt.Sprintf("Freehand-%s-x86_64.AppImage", version)
	}
	return ""
}
