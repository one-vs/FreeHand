// Package release finds Freehand's releases on GitHub, picks the newest one a
// build may move to, and downloads a release file only when it matches the
// checksum the same release lists. It has no dependencies beyond the standard
// library, so the command line and the desktop app share it.
package release

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Repo is where releases are published (owner/name).
const Repo = "one-vs/FreeHand"

// CommandTargets are the systems (GOOS/GOARCH) a release has a freehand command
// file for.
var CommandTargets = []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64",
	"windows/arm64"}

// CommandSums is the release file listing the SHA-256 of every command file.
const CommandSums = "SHA256SUMS"

// CommandFile is the release file of the freehand command for a system:
// freehand-<os>-<arch>, with .exe on Windows.
func CommandFile(goos, goarch string) string {
	name := "freehand-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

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

// Source is where a repository's releases are looked up and downloaded from.
type Source struct {
	// API is the releases endpoint (https://api.github.com/repos/<repo>/releases);
	// Downloads the prefix every file must be at
	// (https://github.com/<repo>/releases/download/) and Pages the release pages
	// (https://github.com/<repo>/releases/tag/).
	API, Downloads, Pages string
	// UserAgent is sent with every request.
	UserAgent string
	Client    *http.Client
}

// GitHub is the source of repo's releases on github.com.
func GitHub(repo, userAgent string, client *http.Client) Source {
	return Source{API: "https://api.github.com/repos/" + repo + "/releases",
		Downloads: "https://github.com/" + repo + "/releases/download/",
		Pages:     "https://github.com/" + repo + "/releases/tag/", UserAgent: userAgent, Client: client}
}

func (s Source) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return http.DefaultClient
}

func (s Source) get(ctx context.Context, addr string, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if s.UserAgent != "" {
		req.Header.Set("User-Agent", s.UserAgent)
	}
	return s.client().Do(req)
}

// Releases lists the releases a channel looks at: on "stable" only the latest
// one (none when the repository has none), on "preview" the last hundred.
func (s Source) Releases(ctx context.Context, channel string) ([]Release, error) {
	addr := s.API + "?per_page=100"
	if channel == "stable" {
		addr = s.API + "/latest"
	}
	resp, err := s.get(ctx, addr, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && channel == "stable" {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release discovery failed: %s", resp.Status)
	}
	body := io.LimitReader(resp.Body, 32<<20)
	if channel == "stable" {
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

// AssetURL is the address of the release's file name, only when it is where
// the release's files are published; "" otherwise.
func (s Source) AssetURL(rel Release, name string) string {
	want := s.Downloads + rel.TagName + "/" + url.PathEscape(name)
	for _, a := range rel.Assets {
		if a.Name == name && a.URL == want {
			return a.URL
		}
	}
	return ""
}

// Page is the release's web page.
func (s Source) Page(rel Release) string { return s.Pages + rel.TagName }

// Sum is name's checksum (lower-case hex of hexLen digits) from a checksum list
// at sums ("<hex>  <name>" lines, as sha256sum and sha512sum write them).
func (s Source) Sum(ctx context.Context, sums, name string, hexLen int) (string, error) {
	resp, err := s.get(ctx, sums, "")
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
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && len(fields[0]) == hexLen {
			if _, err := hex.DecodeString(fields[0]); err == nil {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", ErrNoSum
}

// ErrNoSum is a checksum list without a line for the file.
var ErrNoSum = errors.New("the release lists no checksum for this file")

// ErrMismatch is a download whose checksum is not the one the release lists.
var ErrMismatch = errors.New("the download does not match the release's checksum")

// Download fetches addr into file (through file+".part", with mode perm) and
// keeps it only when its hash, as newHash computes it, is want (hex).
func (s Source) Download(ctx context.Context, addr, file string, perm os.FileMode, newHash func() hash.Hash,
	want string) error {
	resp, err := s.get(ctx, addr, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the download failed (%s)", resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	part := file + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	h := newHash()
	_, err = io.Copy(io.MultiWriter(f, h), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != want {
		err = ErrMismatch
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, file)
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
