// Package auth holds the credentials requests are signed with: the ChatGPT plan
// sign-in (OAuth 2.0 authorization code with PKCE against $FREEHAND_AUTH_BASE),
// API keys saved with `freehand login <provider>`, and Google Application Default
// Credentials for Vertex AI.
//
// Credentials live in $FREEHAND_HOME/auth.json, written atomically with mode 0600:
//
//	{"active": <subject>, "accounts": {<subject>: record}, "api_keys": {<VAR>: key}}
//
// The file is edited as raw JSON, so keys this package does not know, and the order
// of all keys, survive every write. Tokens are never logged or printed.
package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/one-vs/freehand-go/internal/home"
)

// Protocol constants of the ChatGPT sign-in.
const (
	AgentName       = "Freehand"
	DynamicClientID = "dynamic_agent_client"
	Resource        = "https://api.openai.com/v1"
	PlanScope       = "chatgpt.tokens.use.direct"
	Scope           = "openid profile email offline_access resource.invoke " + PlanScope
	CallbackPath    = "/auth/callback"
	DefaultPort     = 1455
	UsageURL        = "https://chatgpt.com/settings/usage"
	// RefreshMargin: a token this close to expiry is refreshed before use, so no
	// request starts with a token about to lapse.
	RefreshMargin = 300 * time.Second
	// EnvAuthBase overrides the sign-in server.
	EnvAuthBase = "FREEHAND_AUTH_BASE"
	// LockFile serialises read-modify-write of auth.json across processes.
	LockFile   = "auth.lock"
	HostIDFile = "host_id"
)

// terminalRefreshErrors: after these the token set is unusable; it is cleared and
// the person signs in again with the issued client ID.
var terminalRefreshErrors = map[string]bool{
	"invalid_grant": true, "invalid_refresh_token": true, "token_expired": true,
	"refresh_token_expired": true, "refresh_token_invalidated": true, "refresh_token_reused": true,
}

// ErrNeedLogin matches (errors.Is) every error meaning there are no usable
// credentials and the person has to sign in.
var ErrNeedLogin = errors.New("auth: sign-in needed")

// Error is a sign-in or refresh problem: temporary unless NeedLogin is set.
type Error struct {
	Msg       string
	NeedLogin bool
}

func (e *Error) Error() string { return e.Msg }

// Is reports whether target is ErrNeedLogin and this error means it.
func (e *Error) Is(target error) bool { return target == ErrNeedLogin && e.NeedLogin }

func authErr(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }
func needLogin(format string, a ...any) error {
	return &Error{Msg: fmt.Sprintf(format, a...), NeedLogin: true}
}

var errNotSignedIn = needLogin("not signed in with ChatGPT; run `freehand login`")

// Base is the sign-in server: $FREEHAND_AUTH_BASE or https://auth.openai.com,
// without a trailing slash.
func Base() string {
	b := os.Getenv(EnvAuthBase)
	if b == "" {
		b = "https://auth.openai.com"
	}
	return strings.TrimRight(b, "/")
}

// Account is the readable part of one account record in auth.json.
type Account struct {
	Subject      string
	Email        string
	Issuer       string
	ClientID     string
	AccessToken  string
	RefreshToken string
	IDToken      string
	TokenType    string
	ExpiresAt    float64 // unix seconds
	Scopes       []string
	PlanUsage    bool
	SavedAt      string
}

func parseAccount(r gjson.Result) *Account {
	a := &Account{
		Subject: r.Get("subject").String(), Email: r.Get("email").String(), Issuer: r.Get("issuer").String(),
		ClientID: r.Get("client_id").String(), AccessToken: r.Get("access_token").String(),
		RefreshToken: r.Get("refresh_token").String(), IDToken: r.Get("id_token").String(),
		TokenType: r.Get("token_type").String(), ExpiresAt: r.Get("expires_at").Float(),
		PlanUsage: r.Get("plan_usage").Bool(), SavedAt: r.Get("saved_at").String(),
	}
	for _, s := range r.Get("scopes").Array() {
		a.Scopes = append(a.Scopes, s.String())
	}
	return a
}

// Store is auth.json in one home directory, plus the per-install host ID.
type Store struct {
	Root string
	// HTTP is the client for the sign-in server; nil means a client with a 60 s timeout.
	HTTP *http.Client
	// Now and Sleep are the clock; nil means the real one.
	Now   func() time.Time
	Sleep func(time.Duration)
}

// NewStore returns the store under the home directory.
func NewStore() *Store { return &Store{Root: home.Dir()} }

// Path is the auth.json file.
func (s *Store) Path() string { return filepath.Join(s.Root, home.AuthFile) }

func (s *Store) lockPath() string { return filepath.Join(s.Root, LockFile) }

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) sleep(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (s *Store) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (s *Store) unix() float64 {
	t := s.now()
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// load returns auth.json as raw JSON, with "active" (null) and "accounts" ({})
// appended when missing; a missing file reads as {}.
func (s *Store) load() ([]byte, error) {
	raw, err := home.ReadFile(s.Path())
	if errors.Is(err, os.ErrNotExist) {
		raw = []byte("{}")
	} else if err != nil {
		return nil, err
	}
	if !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return nil, fmt.Errorf("auth: %s is not a JSON object", s.Path())
	}
	if !gjson.GetBytes(raw, "active").Exists() {
		if raw, err = sjson.SetRawBytes(raw, "active", []byte("null")); err != nil {
			return nil, err
		}
	}
	if !gjson.GetBytes(raw, "accounts").Exists() {
		if raw, err = sjson.SetRawBytes(raw, "accounts", []byte("{}")); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// save writes raw laid out with one-space indentation and ASCII-only strings.
func (s *Store) save(raw []byte) error {
	out, err := home.FormatJSON(raw, true)
	if err != nil {
		return err
	}
	return home.WriteSecret(s.Path(), out)
}

func (s *Store) withLock(fn func() error) error { return home.WithLock(s.lockPath(), fn) }

// esc makes key a single literal path element for gjson/sjson.
func esc(key string) string {
	var b strings.Builder
	for _, r := range key {
		if strings.ContainsRune(`\.*?|#@!:{}[]()=<>%,~"`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func activeSubject(raw []byte) string { return gjson.GetBytes(raw, "active").String() }

func activePath(raw []byte) string {
	if sub := activeSubject(raw); sub != "" && gjson.GetBytes(raw, "active").Type == gjson.String {
		return "accounts." + esc(sub)
	}
	return ""
}

func activeAccount(raw []byte) *Account {
	p := activePath(raw)
	if p == "" {
		return nil
	}
	r := gjson.GetBytes(raw, p)
	if !r.IsObject() {
		return nil
	}
	return parseAccount(r)
}

// HostID is the opaque, stable per-install ID (urn:uuid form), created on first use.
func (s *Store) HostID() (string, error) {
	path := filepath.Join(s.Root, HostIDFile)
	if b, err := home.ReadFile(path); err == nil {
		if v := strings.TrimSpace(string(b)); strings.HasPrefix(v, "urn:uuid:") {
			return v, nil
		}
	}
	v := "urn:uuid:" + uuid4()
	return v, home.WriteSecret(path, []byte(v+"\n"))
}

// Active is the active account, or nil when there is none.
func (s *Store) Active() (*Account, error) {
	raw, err := s.load()
	if err != nil {
		return nil, err
	}
	return activeAccount(raw), nil
}

// HasLogin reports whether the active account holds a refresh token with plan usage.
func (s *Store) HasLogin() bool {
	a, err := s.Active()
	return err == nil && a != nil && a.RefreshToken != "" && a.PlanUsage
}

// APIKeys are the keys saved with `freehand login <provider>`, each under the name
// of the environment variable it stands in for. Unreadable files give none.
func (s *Store) APIKeys() map[string]string {
	keys := map[string]string{}
	raw, err := s.load()
	if err != nil {
		return keys
	}
	gjson.GetBytes(raw, "api_keys").ForEach(func(k, v gjson.Result) bool {
		if v.Type == gjson.String && v.Str != "" {
			keys[k.String()] = v.Str
		}
		return true
	})
	return keys
}

// SetAPIKey saves value under name. It always reports a change.
func (s *Store) SetAPIKey(name, value string) (bool, error) { return s.setAPIKey(name, &value) }

// RemoveAPIKey removes the key saved under name and reports whether there was one.
func (s *Store) RemoveAPIKey(name string) (bool, error) { return s.setAPIKey(name, nil) }

func (s *Store) setAPIKey(name string, value *string) (changed bool, err error) {
	err = s.withLock(func() error {
		raw, err := s.load()
		if err != nil {
			return err
		}
		keysRaw := []byte("{}")
		if r := gjson.GetBytes(raw, "api_keys"); r.IsObject() {
			keysRaw = []byte(r.Raw)
		}
		path := esc(name)
		if value == nil {
			if !gjson.GetBytes(keysRaw, path).Exists() {
				return nil
			}
			if keysRaw, err = sjson.DeleteBytes(keysRaw, path); err != nil {
				return err
			}
		} else if keysRaw, err = sjson.SetBytes(keysRaw, path, *value); err != nil {
			return err
		}
		if raw, err = sjson.SetRawBytes(raw, "api_keys", keysRaw); err != nil {
			return err
		}
		changed = true
		return s.save(raw)
	})
	return changed, err
}

// APIKey is the key named envName: from the environment, else the one saved in
// auth.json under that name; "" when there is none.
func APIKey(envName string) string {
	if envName == "" {
		return ""
	}
	if v := os.Getenv(envName); v != "" {
		return v
	}
	return NewStore().APIKeys()[envName]
}

// AccessToken is a valid access token for the active ChatGPT account, refreshed
// when it is within RefreshMargin of expiry or when force is set (the service
// refused the last one). Refreshes are serialised across processes: refresh tokens
// rotate, and a second refresh with the same one would invalidate the sign-in.
func (s *Store) AccessToken(ctx context.Context, force bool) (string, error) {
	acct, err := s.Active()
	if err != nil {
		return "", err
	}
	if acct == nil || acct.RefreshToken == "" {
		return "", errNotSignedIn
	}
	margin := RefreshMargin.Seconds()
	if !force && acct.ExpiresAt-margin > s.unix() {
		return acct.AccessToken, nil
	}
	seen := acct.AccessToken
	var token string
	err = s.withLock(func() error {
		raw, err := s.load() // another process may have refreshed while this one waited
		if err != nil {
			return err
		}
		acct := activeAccount(raw)
		if acct == nil || acct.RefreshToken == "" {
			return errNotSignedIn
		}
		fresh := acct.ExpiresAt-margin > s.unix()
		if fresh && (!force || acct.AccessToken != seen) {
			token = acct.AccessToken
			return nil
		}
		resp, status, body, err := s.postForm(ctx, Base()+"/api/accounts/oauth/token", url.Values{
			"grant_type": {"refresh_token"}, "client_id": {acct.ClientID},
			"refresh_token": {acct.RefreshToken}, "resource": {Resource}}) // no scope: keep the grant
		if err != nil {
			return authErr("token refresh failed (%s)", err)
		}
		if status >= 400 {
			code := ErrorCode(body)
			if terminalRefreshErrors[code] {
				if raw, err = clearTokens(raw, activePath(raw)); err != nil {
					return err
				}
				if err := s.save(raw); err != nil {
					return err
				}
				return needLogin("the ChatGPT sign-in is no longer valid (%s); run `freehand login`", code)
			}
			return authErr("token refresh failed (HTTP %d, %s)", status, orStr(code, "no error code"))
		}
		p := activePath(raw)
		acctRaw, err := s.applyTokenResponse([]byte(gjson.GetBytes(raw, p).Raw), resp)
		if err != nil {
			return err
		}
		if raw, err = sjson.SetRawBytes(raw, p, acctRaw); err != nil {
			return err
		}
		if err := s.save(raw); err != nil {
			return err
		}
		token = gjson.GetBytes(acctRaw, "access_token").String()
		return nil
	})
	return token, err
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func clearTokens(raw []byte, acctPath string) ([]byte, error) {
	var err error
	for _, k := range []string{"access_token", "refresh_token", "id_token", "expires_at"} {
		if raw, err = sjson.DeleteBytes(raw, acctPath+"."+k); err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// truthy reports whether a token-response field is present and non-empty.
func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.String:
		return r.Str != ""
	case gjson.Number:
		return r.Num != 0
	case gjson.True:
		return true
	case gjson.JSON:
		return r.Raw != "{}" && r.Raw != "[]"
	}
	return false
}

// applyTokenResponse replaces access token, expiry, scopes and the (rotated)
// refresh token of the account record acct together.
func (s *Store) applyTokenResponse(acct []byte, tok gjson.Result) ([]byte, error) {
	for _, f := range []string{"access_token", "refresh_token", "expires_in"} {
		if !truthy(tok.Get(f)) {
			return nil, authErr("token response is missing %s", f)
		}
	}
	expiresIn, err := strconv.ParseFloat(strings.TrimSpace(tok.Get("expires_in").String()), 64)
	if err != nil {
		return nil, authErr("token response has a malformed expires_in")
	}
	scopes := strings.Fields(tok.Get("scope").String())
	if !truthy(tok.Get("scope")) {
		scopes = nil
	}
	if len(scopes) == 0 {
		for _, v := range gjson.GetBytes(acct, "scopes").Array() {
			scopes = append(scopes, v.String())
		}
	}
	if scopes == nil {
		scopes = []string{}
	}
	plan := false
	for _, sc := range scopes {
		plan = plan || sc == PlanScope
	}
	tokenType := tok.Get("token_type").String()
	if !truthy(tok.Get("token_type")) {
		tokenType = "Bearer"
	}
	scopesJSON, _ := json.Marshal(scopes)
	sets := []struct {
		key string
		raw string
	}{
		{"access_token", jsonStr(tok.Get("access_token").String())},
		{"refresh_token", jsonStr(tok.Get("refresh_token").String())},
		{"token_type", jsonStr(tokenType)},
		{"expires_at", pyFloat(s.unix() + expiresIn)},
		{"scopes", string(scopesJSON)},
		{"plan_usage", strconv.FormatBool(plan)},
		{"saved_at", jsonStr(s.now().UTC().Format("2006-01-02T15:04:05Z"))},
	}
	if truthy(tok.Get("id_token")) {
		sets = append(sets, struct {
			key string
			raw string
		}{"id_token", jsonStr(tok.Get("id_token").String())})
	}
	for _, kv := range sets {
		if acct, err = sjson.SetRawBytes(acct, kv.key, []byte(kv.raw)); err != nil {
			return nil, err
		}
	}
	return acct, nil
}

func jsonStr(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// pyFloat writes f the way the stored files spell floats: the shortest digits that
// read back as f, fixed notation for exponents -4..15 (always with a fraction
// part), scientific otherwise.
func pyFloat(f float64) string {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return "null"
	}
	exp := 0
	if f != 0 {
		e := strconv.FormatFloat(f, 'e', -1, 64)
		exp, _ = strconv.Atoi(e[strings.IndexByte(e, 'e')+1:])
	}
	if exp < -4 || exp >= 16 {
		return strconv.FormatFloat(f, 'e', -1, 64)
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(out, ".") {
		out += ".0"
	}
	return out
}

// ErrorCode extracts the error code from an OAuth or API error body: error.code,
// error.type, a string error, or a top-level code.
func ErrorCode(body []byte) string {
	r := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !r.IsObject() {
		return ""
	}
	e := r.Get("error")
	if e.IsObject() {
		if c := e.Get("code").String(); c != "" {
			return c
		}
		return e.Get("type").String()
	}
	if e.Type == gjson.String {
		return e.Str
	}
	if e.Exists() {
		return ""
	}
	return r.Get("code").String()
}

// postForm posts fields and returns the parsed JSON body of a 2xx/3xx response, or
// the status and raw body of an error response.
func (s *Store) postForm(ctx context.Context, endpoint string, fields url.Values) (gjson.Result, int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(fields.Encode()))
	if err != nil {
		return gjson.Result{}, 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return s.do(req)
}

func (s *Store) do(req *http.Request) (gjson.Result, int, []byte, error) {
	resp, err := s.client().Do(req)
	if err != nil {
		return gjson.Result{}, 0, nil, transportErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return gjson.Result{}, 0, nil, transportErr(err)
	}
	if resp.StatusCode >= 400 {
		return gjson.Result{}, resp.StatusCode, body, nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	if !gjson.ValidBytes(body) {
		return gjson.Result{}, 0, nil, errors.New("malformed JSON response")
	}
	return gjson.ParseBytes(body), resp.StatusCode, body, nil
}

// transportErr names the kind of network failure without echoing the request URL.
func transportErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return errors.New("timeout")
		}
		return ue.Err
	}
	return err
}

func uuid4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
