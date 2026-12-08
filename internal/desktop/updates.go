package desktop

import (
	"bufio"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Repo is where releases are published (owner/name).
var Repo = "one-vs/FreeHand"

// Channel is the update channel of this build: "stable" (latest release only),
// "preview" (prereleases too) or "" (a development build: no updates).
var Channel = ""

// SumsName is the release asset that lists every artifact's SHA-512.
const SumsName = "SHA512SUMS"

// Release is a GitHub release, as far as updates go.
type Release struct {
	TagName    string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []Asset `json:"assets"`
}

// Asset is a file of a release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// Version is the release's version, without the "v".
func (r Release) Version() string { return strings.TrimPrefix(r.TagName, "v") }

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

func (u *Updater) releases(ctx context.Context) ([]Release, error) {
	addr := u.API + "?per_page=100"
	if u.Channel == "stable" {
		addr = u.API + "/latest"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Freehand-desktop")
	resp, err := u.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && u.Channel == "stable" {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release discovery failed: %s", resp.Status)
	}
	body := io.LimitReader(resp.Body, 32<<20)
	if u.Channel == "stable" {
		var r Release
		if err := json.NewDecoder(body).Decode(&r); err != nil {
			return nil, err
		}
		return []Release{r}, nil
	}
	var rs []Release
	if err := json.NewDecoder(body).Decode(&rs); err != nil {
		return nil, err
	}
	return rs, nil
}

// asset is the address of the release's file name, when it is where the
// release's files are published.
func (u *Updater) asset(rel Release, name string) string {
	want := u.Downloads + rel.TagName + "/" + url.PathEscape(name)
	for _, a := range rel.Assets {
		if a.Name == name && a.URL == want {
			return a.URL
		}
	}
	return ""
}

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
	want, err := u.sum(ctx, sums, name)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, installer, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Freehand-desktop")
	resp, err := u.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the download failed (%s)", resp.Status)
	}
	dir := filepath.Join(u.Dir, rel.TagName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file := filepath.Join(dir, name)
	f, err := os.OpenFile(file+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700)
	if err != nil {
		return "", err
	}
	h := sha512.New()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != want {
		err = errors.New("the download does not match the release's SHA-512")
	}
	if err != nil {
		os.Remove(file + ".part")
		return "", err
	}
	return file, os.Rename(file+".part", file)
}

// sum is name's SHA-512 (hex) from the release's list ("<hex>  <name>" lines).
func (u *Updater) sum(ctx context.Context, sums, name string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sums, nil)
	if err != nil {
		return "", err
	}
	resp, err := u.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the checksum list could not be read (%s)", resp.Status)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && len(fields[0]) == 128 {
			if _, err := hex.DecodeString(fields[0]); err == nil {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", errors.New("the release lists no SHA-512 for this installer")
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

// Latest is the newest release above current on channel: no drafts, tags
// "v<semver>", and on "stable" no prereleases.
func Latest(releases []Release, current, channel string) (Release, bool) {
	cur, ok := parseSemver(current)
	if !ok {
		return Release{}, false
	}
	var found []Release
	for _, r := range releases {
		v, ok := parseSemver(r.Version())
		if r.Draft || !ok || r.TagName != "v"+r.Version() || compareSemver(v, cur) <= 0 {
			continue
		}
		if channel != "preview" && (r.Prerelease || v.pre != nil) {
			continue
		}
		found = append(found, r)
	}
	if len(found) == 0 {
		return Release{}, false
	}
	sort.Slice(found, func(i, j int) bool {
		a, _ := parseSemver(found[i].Version())
		b, _ := parseSemver(found[j].Version())
		return compareSemver(a, b) > 0
	})
	return found[0], true
}

type semver struct {
	core [3]int
	pre  []string
}

func parseSemver(s string) (semver, bool) {
	var v semver
	s, _, _ = strings.Cut(s, "+")
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || (len(p) > 1 && p[0] == '0') {
			return v, false
		}
		v.core[i] = n
	}
	if hasPre {
		if pre == "" {
			return v, false
		}
		v.pre = strings.Split(pre, ".")
	}
	return v, true
}

func compareSemver(a, b semver) int {
	for i := range a.core {
		if a.core[i] != b.core[i] {
			if a.core[i] < b.core[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case a.pre == nil && b.pre == nil:
		return 0
	case a.pre == nil:
		return 1
	case b.pre == nil:
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		x, y := a.pre[i], b.pre[i]
		nx, ex := strconv.Atoi(x)
		ny, ey := strconv.Atoi(y)
		switch {
		case x == y:
			continue
		case ex == nil && ey == nil:
			if nx < ny {
				return -1
			}
			return 1
		case ex == nil:
			return -1
		case ey == nil:
			return 1
		case x < y:
			return -1
		default:
			return 1
		}
	}
	return len(a.pre) - len(b.pre)
}
