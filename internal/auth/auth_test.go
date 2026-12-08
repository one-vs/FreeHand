package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// fixtureTime is the clock the compatibility fixtures were written with.
var fixtureTime = time.Unix(1765000000, 250_000_000)

// fakeOAuth is a sign-in server: authorization-code exchange with PKCE, rotating
// refresh tokens, discovery and revocation.
type fakeOAuth struct {
	t   *testing.T
	srv *httptest.Server

	mu            sync.Mutex
	challenge     string
	nonce         string
	redirect      string
	refreshToken  string // the only refresh token currently accepted
	refreshes     int
	refreshDelay  time.Duration
	refreshError  string // when set, refresh answers 400 with this code
	revoked       []string
	tokenCounter  int
	expiresIn     int
	tokenRequests []url.Values
}

func newFakeOAuth(t *testing.T) *fakeOAuth {
	f := &fakeOAuth{t: t, expiresIn: 3600}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	t.Setenv(EnvAuthBase, f.srv.URL+"/")
	return f
}

func jwt(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func (f *fakeOAuth) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/accounts/oauth/token":
		f.tokenRequests = append(f.tokenRequests, r.PostForm)
		if r.PostForm.Get("resource") != Resource {
			http.Error(w, `{"error":"invalid_target"}`, 400)
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.PostForm.Get("code") != "the-code" ||
				r.PostForm.Get("redirect_uri") != f.redirect || r.PostForm.Get("client_id") != "app_issued" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			f.tokenCounter++
			f.refreshToken = fmt.Sprintf("rt%d", f.tokenCounter)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("at%d", f.tokenCounter), "refresh_token": f.refreshToken,
				"expires_in": f.expiresIn, "scope": "openid " + PlanScope, "token_type": "Bearer",
				"id_token": jwt(map[string]any{"iss": f.srv.URL, "aud": []string{"app_issued"}, "sub": "user-1",
					"email": "jörg@example.com", "nonce": f.nonce, "exp": time.Now().Unix() + 3600}),
			})
		case "refresh_token":
			f.refreshes++
			if f.refreshDelay > 0 {
				f.mu.Unlock()
				time.Sleep(f.refreshDelay)
				f.mu.Lock()
			}
			if f.refreshError != "" {
				w.WriteHeader(400)
				_, _ = fmt.Fprintf(w, `{"error":%q}`, f.refreshError)
				return
			}
			if r.PostForm.Get("refresh_token") != f.refreshToken {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"refresh_token_reused"}`))
				return
			}
			f.tokenCounter++
			f.refreshToken = fmt.Sprintf("rt%d", f.tokenCounter)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("at%d", f.tokenCounter),
				"refresh_token": f.refreshToken, "expires_in": 7200})
		}
	case "/.well-known/openid-configuration":
		_ = json.NewEncoder(w).Encode(map[string]string{"revocation_endpoint": f.srv.URL + "/revoke"})
	case "/revoke":
		f.revoked = append(f.revoked, r.PostForm.Get("token"))
	case "/v1/models":
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"a","display_name":"A"},{"slug":"h","visibility":"hide"},{"slug":"b"}]}`))
	default:
		http.NotFound(w, r)
	}
}

// browser plays the person's browser: it checks the authorize link and follows the
// redirect with the given query.
func (f *fakeOAuth) browser(extra url.Values) func(string) error {
	return func(link string) error {
		u, err := url.Parse(link)
		if err != nil {
			return err
		}
		q := u.Query()
		f.mu.Lock()
		f.challenge, f.nonce, f.redirect = q.Get("code_challenge"), q.Get("nonce"), q.Get("redirect_uri")
		f.mu.Unlock()
		if u.Path != "/api/accounts/authorize" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != Scope ||
			!strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") || !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") {
			f.t.Errorf("bad authorize link %s", link)
		}
		cb := url.Values{"state": {q.Get("state")}, "code": {"the-code"}, "client_id": {"app_issued"}}
		for k, v := range extra {
			cb[k] = v
		}
		go func() {
			resp, err := http.Get(q.Get("redirect_uri") + "?" + cb.Encode())
			if err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
}

func newStore(t *testing.T) *Store {
	return &Store{Root: t.TempDir(), Sleep: func(time.Duration) {}}
}

func fixture(t *testing.T, name string) []byte {
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "auth", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func expectFile(t *testing.T, s *Store, name string) {
	t.Helper()
	got, _ := os.ReadFile(s.Path())
	if want := fixture(t, name); !bytes.Equal(got, want) {
		t.Fatalf("auth.json differs from %s:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

// TestCompatFixtures repeats the edits that produced testdata/compat/auth (gen.py)
// and expects the same bytes at every step.
func TestCompatFixtures(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	s.Now = func() time.Time { return fixtureTime }
	tok := gjson.Parse(`{"access_token":"at1","refresh_token":"rt1","id_token":"idt1","expires_in":3600,"scope":"openid ` + PlanScope + `"}`)
	claims := map[string]any{"sub": "user-1", "email": "jörg@example.com", "iss": "http://issuer"}
	acct, first, err := s.saveLogin(claims, "app_issued", "urn:uuid:00000000-0000-4000-8000-000000000000", tok)
	if err != nil || !first || acct.Email != "jörg@example.com" || !acct.PlanUsage {
		t.Fatalf("saveLogin: %+v %v %v", acct, first, err)
	}
	expectFile(t, s, "login.json")

	f.mu.Lock()
	f.refreshToken = "rt1"
	f.mu.Unlock()
	f.mu.Lock()
	f.tokenCounter = 1
	f.mu.Unlock()
	at, err := s.AccessToken(context.Background(), true)
	if err != nil || at != "at2" {
		t.Fatalf("refresh: %q %v", at, err)
	}
	expectFile(t, s, "refresh.json")

	if _, err := s.SetAPIKey("OPENAI_API_KEY", "sk-test"); err != nil {
		t.Fatal(err)
	}
	expectFile(t, s, "apikey.json")
	_, _ = s.SetAPIKey("ANTHROPIC_API_KEY", "sk-ant")
	if ch, _ := s.RemoveAPIKey("OPENAI_API_KEY"); !ch {
		t.Fatal("remove reported no change")
	}
	if ch, _ := s.RemoveAPIKey("OPENAI_API_KEY"); ch {
		t.Fatal("second remove reported a change")
	}
	expectFile(t, s, "apikey_removed.json")

	revoked, err := s.Logout(context.Background())
	if err != nil || !revoked || len(f.revoked) != 1 || f.revoked[0] != "rt2" {
		t.Fatalf("logout: %v %v %v", revoked, err, f.revoked)
	}
	expectFile(t, s, "logout.json")

	s2 := newStore(t)
	_, _ = s2.SetAPIKey("OPENAI_API_KEY", "sk-test")
	expectFile(t, s2, "apikey_fresh.json")
}

// TestCompatRoundTrip reads every fixture and writes it back unchanged.
func TestCompatRoundTrip(t *testing.T) {
	for _, name := range []string{"login.json", "refresh.json", "apikey.json", "apikey_removed.json", "logout.json"} {
		s := newStore(t)
		if err := os.WriteFile(s.Path(), fixture(t, name), 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := s.load()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(raw); err != nil {
			t.Fatal(err)
		}
		expectFile(t, s, name)
	}
}

func TestLoginPKCE(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	var said string
	acct, first, err := s.Login(context.Background(), LoginOptions{Port: DefaultPort, OpenBrowser: f.browser(nil),
		Notify: func(m string) { said = m }, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !first || acct.Subject != "user-1" || acct.ClientID != "app_issued" || acct.AccessToken != "at1" || !acct.PlanUsage {
		t.Fatalf("account %+v first=%v", acct, first)
	}
	if !strings.Contains(said, f.srv.URL+"/api/accounts/authorize?") || !strings.Contains(said, "agent_name_hint=Freehand") {
		t.Fatalf("notify %q", said)
	}
	if !s.HasLogin() {
		t.Fatal("HasLogin false after sign-in")
	}
	if info, err := os.Stat(s.Path()); err != nil || (info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Fatalf("auth.json mode: %v %v", info, err)
	}
	// Signing in again re-uses the issued client and hints the email.
	var link string
	acct, first, err = s.Login(context.Background(), LoginOptions{Port: DefaultPort,
		OpenBrowser: func(l string) error { link = l; return f.browser(url.Values{"client_id": {""}})(l) },
		Notify:      func(string) {}, Timeout: 10 * time.Second})
	if err != nil || first || acct.AccessToken != "at2" {
		t.Fatalf("re-login: %+v %v %v", acct, first, err)
	}
	u, _ := url.Parse(link)
	if u.Query().Get("client_id") != "app_issued" || u.Query().Get("login_hint") != "jörg@example.com" || u.Query().Has("agent_name_hint") {
		t.Fatalf("re-login link %s", link)
	}
}

func TestLoginNoBrowserAndStateCheck(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	links := make(chan string, 1)
	opened := false
	var redirect string
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Login(context.Background(), LoginOptions{Port: DefaultPort, NoBrowser: true,
			OpenBrowser: func(string) error { opened = true; return nil },
			Notify:      func(m string) { links <- m[strings.LastIndex(m, "\n")+1:] },
			Ready:       func(r string) { redirect = r }, Timeout: 10 * time.Second})
		done <- err
	}()
	link := <-links
	// A callback with a foreign state is refused and the sign-in keeps waiting.
	resp, err := http.Get(redirect + "?state=wrong&code=x")
	if err != nil || resp.StatusCode != 400 {
		t.Fatalf("foreign state: %v %v", resp, err)
	}
	resp.Body.Close()
	resp, err = http.Get(strings.Replace(redirect, CallbackPath, "/other", 1))
	if err != nil || resp.StatusCode != 404 {
		t.Fatalf("other path: %v %v", resp, err)
	}
	resp.Body.Close()
	_ = f.browser(nil)(link)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if opened {
		t.Fatal("browser opened with NoBrowser")
	}
}

func TestLoginErrors(t *testing.T) {
	cases := map[string]url.Values{
		"not completed (access_denied)": {"error": {"access_denied"}},
		"missing_code":                  {"code": {""}},
		"registration incomplete":       {"client_id": {DynamicClientID}},
	}
	for want, extra := range cases {
		f := newFakeOAuth(t)
		s := newStore(t)
		_, _, err := s.Login(context.Background(), LoginOptions{Port: DefaultPort, OpenBrowser: f.browser(extra),
			Notify: func(string) {}, Timeout: 10 * time.Second})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
		if _, err := os.Stat(s.Path()); err == nil {
			t.Errorf("%s: auth.json written", want)
		}
	}
	// Timeout.
	newFakeOAuth(t)
	_, _, err := newStore(t).Login(context.Background(), LoginOptions{Port: DefaultPort, NoBrowser: true,
		Notify: func(string) {}, Timeout: 50 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout: %v", err)
	}
}

// signedIn writes an account whose token expires in d.
func signedIn(t *testing.T, f *fakeOAuth, s *Store, d time.Duration) {
	t.Helper()
	tok := gjson.Parse(fmt.Sprintf(`{"access_token":"at0","refresh_token":"rt0","expires_in":%d,"scope":"%s"}`,
		int(d.Seconds()), PlanScope))
	if _, _, err := s.saveLogin(map[string]any{"sub": "user-1", "iss": "x"}, "app_issued", "urn:uuid:x", tok); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.refreshToken = "rt0"
	f.mu.Unlock()
}

func TestRefreshMargin(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	signedIn(t, f, s, 400*time.Second)
	if at, err := s.AccessToken(context.Background(), false); err != nil || at != "at0" || f.refreshes != 0 {
		t.Fatalf("fresh token: %q %v refreshes=%d", at, err, f.refreshes)
	}
	signedIn(t, f, s, 200*time.Second) // inside the 300 s margin
	if at, err := s.AccessToken(context.Background(), false); err != nil || at != "at1" || f.refreshes != 1 {
		t.Fatalf("near expiry: %q %v refreshes=%d", at, err, f.refreshes)
	}
	if got := f.tokenRequests[0]; got.Get("client_id") != "app_issued" || got.Has("scope") {
		t.Fatalf("refresh request %v", got)
	}
}

func TestRefreshTerminalAndTemporary(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	signedIn(t, f, s, time.Second)
	f.mu.Lock()
	f.refreshError = "temporarily_unavailable"
	f.mu.Unlock()
	_, err := s.AccessToken(context.Background(), false)
	if err == nil || errors.Is(err, ErrNeedLogin) || !strings.Contains(err.Error(), "HTTP 400, temporarily_unavailable") {
		t.Fatalf("temporary: %v", err)
	}
	f.mu.Lock()
	f.refreshError = "invalid_grant"
	f.mu.Unlock()
	_, err = s.AccessToken(context.Background(), false)
	if !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("terminal: %v", err)
	}
	acct, _ := s.Active()
	if acct.RefreshToken != "" || acct.AccessToken != "" || acct.ClientID != "app_issued" {
		t.Fatalf("tokens not cleared: %+v", acct)
	}
	if _, err := s.AccessToken(context.Background(), false); !errors.Is(err, ErrNeedLogin) {
		t.Fatalf("after clear: %v", err)
	}
}

const raceChildEnv = "FREEHAND_AUTH_RACE_CHILD"

// TestMain lets the refresh-race test re-run this binary as a second process.
func TestMain(m *testing.M) {
	if root := os.Getenv(raceChildEnv); root != "" {
		at, err := (&Store{Root: root}).AccessToken(context.Background(), false)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(at)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestRefreshRaceProcesses: two processes find the same expired token at once; the
// sign-in server sees one refresh (a second would reuse the rotated refresh token)
// and both get the new access token.
func TestRefreshRaceProcesses(t *testing.T) {
	f := newFakeOAuth(t)
	f.mu.Lock()
	f.refreshDelay = 500 * time.Millisecond
	f.mu.Unlock()
	s := newStore(t)
	signedIn(t, f, s, time.Second)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]bytes.Buffer, 2)
	cmds := make([]*exec.Cmd, 2)
	for i := range cmds {
		cmds[i] = exec.Command(exe, "-test.run=^$")
		cmds[i].Env = append(os.Environ(), raceChildEnv+"="+s.Root)
		cmds[i].Stdout = &out[i]
		cmds[i].Stderr = os.Stderr
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatalf("child %d: %v", i, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refreshes != 1 || out[0].String() != "at1" || out[1].String() != "at1" {
		t.Fatalf("refreshes=%d tokens=%q,%q", f.refreshes, out[0].String(), out[1].String())
	}
}

// TestForceRefreshOnce: a forced refresh in two goroutines after a rejected token
// refreshes once; the second sees the token changed and takes it.
func TestForceRefreshOnce(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	signedIn(t, f, s, time.Hour)
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = s.AccessToken(context.Background(), true)
		}()
	}
	wg.Wait()
	if f.refreshes > 2 || got[0] == "at0" || got[1] == "at0" {
		t.Fatalf("refreshes=%d got=%v", f.refreshes, got)
	}
}

func TestNotSignedIn(t *testing.T) {
	newFakeOAuth(t)
	s := newStore(t)
	if _, err := s.AccessToken(context.Background(), false); !errors.Is(err, ErrNeedLogin) {
		t.Fatal(err)
	}
	if ok, err := s.Logout(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if s.HasLogin() {
		t.Fatal("HasLogin without account")
	}
}

func TestLogoutRetries(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	signedIn(t, f, s, time.Hour)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(503)
	}))
	defer srv.Close()
	t.Setenv(EnvAuthBase, srv.URL)
	var slept []time.Duration
	s.Sleep = func(d time.Duration) { slept = append(slept, d) }
	ok, err := s.Logout(context.Background())
	if ok || err != nil || calls != 3 || len(slept) != 3 || slept[2] != 3*time.Second {
		t.Fatalf("ok=%v err=%v calls=%d slept=%v", ok, err, calls, slept)
	}
	if acct, _ := s.Active(); acct.RefreshToken != "" {
		t.Fatal("tokens kept after failed revocation")
	}
}

func TestListModels(t *testing.T) {
	f := newFakeOAuth(t)
	got, err := newStore(t).ListModels(context.Background(), "tok", f.srv.URL+"/v1/")
	if err != nil || fmt.Sprint(got) != "[{a A} {b b}]" {
		t.Fatalf("%v %v", got, err)
	}
}

func TestAPIKey(t *testing.T) {
	root := t.TempDir()
	t.Setenv("FREEHAND_HOME", root)
	t.Setenv("FH_TEST_KEY", "")
	if APIKey("FH_TEST_KEY") != "" || APIKey("") != "" {
		t.Fatal("key from nowhere")
	}
	if _, err := (&Store{Root: root}).SetAPIKey("FH_TEST_KEY", "saved"); err != nil {
		t.Fatal(err)
	}
	if APIKey("FH_TEST_KEY") != "saved" {
		t.Fatal("saved key not found")
	}
	t.Setenv("FH_TEST_KEY", "env")
	if APIKey("FH_TEST_KEY") != "env" {
		t.Fatal("environment does not win")
	}
}

func TestUnknownKeysSurvive(t *testing.T) {
	f := newFakeOAuth(t)
	s := newStore(t)
	in := "{\n \"x_future\": [\n  1.50\n ],\n \"active\": \"a.b\",\n \"accounts\": {\n  \"a.b\": {\n   \"client_id\": \"c\",\n   \"refresh_token\": \"rt0\",\n   \"extra\": {}\n  }\n }\n}\n"
	_ = os.WriteFile(s.Path(), []byte(in), 0o600)
	f.mu.Lock()
	f.refreshToken = "rt0"
	f.mu.Unlock()
	if _, err := s.AccessToken(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(s.Path())
	if !strings.HasPrefix(string(got), "{\n \"x_future\": [\n  1.50\n ],\n \"active\": \"a.b\",\n \"accounts\": {\n  \"a.b\": {\n   \"client_id\": \"c\",\n   \"refresh_token\": \"rt1\",\n   \"extra\": {},\n   \"access_token\": \"at1\"") {
		t.Fatalf("layout changed:\n%s", got)
	}
}

func TestPyFloat(t *testing.T) {
	for f, want := range map[float64]string{1765007200.25: "1765007200.25", 3600: "3600.0", 0: "0.0",
		1e16: "1e+16", 1.5e16: "1.5e+16", 0.0001: "0.0001", 0.00001: "1e-05", 1e15: "1000000000000000.0", -2.5: "-2.5"} {
		if got := pyFloat(f); got != want {
			t.Errorf("pyFloat(%v) = %s, want %s", f, got, want)
		}
	}
}

func TestErrorCode(t *testing.T) {
	for body, want := range map[string]string{`{"error":{"code":"c","type":"t"}}`: "c", `{"error":{"type":"t"}}`: "t",
		`{"error":"e"}`: "e", `{"code":"k"}`: "k", `nope`: "", `[1]`: ""} {
		if got := ErrorCode([]byte(body)); got != want {
			t.Errorf("%s: %q", body, got)
		}
	}
}
