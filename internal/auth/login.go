package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// LoginOptions configures the browser sign-in.
type LoginOptions struct {
	// NewAccount registers a fresh client instead of re-signing the active account.
	NewAccount bool
	// Port is the loopback callback port; 0 means DefaultPort. When it is taken
	// another free port is used.
	Port int
	// NoBrowser only prints the sign-in link.
	NoBrowser bool
	// OpenBrowser opens the link; nil means the system's default browser.
	OpenBrowser func(url string) error
	// Notify shows a message to the person; nil prints it to stdout.
	Notify func(msg string)
	// Timeout bounds the wait for the browser; 0 means 10 minutes.
	Timeout time.Duration
	// Ready, when set, receives the bound redirect URI before the browser opens.
	Ready func(redirectURI string)
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b64url(b)
}

// JWTClaims decodes the payload of a JWT without checking its signature.
func JWTClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil, authErr("malformed ID token (no payload)")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, authErr("malformed ID token (%v)", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, authErr("malformed ID token (%v)", err)
	}
	return claims, nil
}

func claimFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// checkIDToken validates the ID token's claims. It comes straight from the token
// endpoint over TLS, which OpenID Connect Core 3.1.3.7 accepts in place of a
// signature check.
func (s *Store) checkIDToken(idToken, clientID, nonce string) (map[string]any, error) {
	claims, err := JWTClaims(idToken)
	if err != nil {
		return nil, err
	}
	if iss, _ := claims["iss"].(string); iss != Base() {
		return nil, authErr("ID token issuer does not match")
	}
	found := false
	switch aud := claims["aud"].(type) {
	case string:
		found = aud == clientID
	case []any:
		for _, a := range aud {
			found = found || a == clientID
		}
	}
	if !found {
		return nil, authErr("ID token audience does not match the issued client ID")
	}
	if claimFloat(claims["exp"]) < s.unix()-60 {
		return nil, authErr("ID token has expired")
	}
	if n, _ := claims["nonce"].(string); n != nonce {
		return nil, authErr("ID token nonce does not match this sign-in")
	}
	if sub, _ := claims["sub"].(string); sub == "" {
		return nil, authErr("ID token has no subject")
	}
	return claims, nil
}

// callback is the loopback listener for the browser redirect, started before the
// browser opens.
type callback struct {
	state  string
	srv    *http.Server
	port   int
	result chan map[string]string
}

func startCallback(state string, port int) (*callback, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil && port != 0 {
		ln, err = net.Listen("tcp", "127.0.0.1:0") // only the port may vary
	}
	if err != nil {
		return nil, err
	}
	cb := &callback{state: state, port: ln.Addr().(*net.TCPAddr).Port, result: make(chan map[string]string, 1)}
	cb.srv = &http.Server{Handler: http.HandlerFunc(cb.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = cb.srv.Serve(ln) }()
	return cb, nil
}

func (cb *callback) redirectURI() string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", cb.port, CallbackPath) // 127.0.0.1, never localhost
}

func page(w http.ResponseWriter, status int, text string) {
	body := "<!doctype html><meta charset=utf-8><title>Freehand</title>" +
		"<body style='font-family:system-ui;padding:3em'><p>" + text + "</p></body>"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func (cb *callback) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != CallbackPath {
		page(w, 404, "Not found.")
		return
	}
	q := map[string]string{}
	for k, vs := range r.URL.Query() {
		for _, v := range vs {
			if v != "" { // blank values count as absent
				q[k] = v
				break
			}
		}
	}
	if q["state"] != cb.state { // validate state before anything else
		page(w, 400, "This sign-in link does not match the pending Freehand sign-in.")
		return
	}
	switch {
	case q["error"] != "":
		page(w, 400, "ChatGPT was not connected. You can close this window.")
	case q["code"] == "":
		page(w, 400, "The callback did not contain an authorization code.")
		q = map[string]string{"error": "missing_code"}
	default:
		page(w, 200, "Signed in. You can close this window and return to the terminal.")
	}
	select {
	case cb.result <- q:
	default:
	}
}

func (cb *callback) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = cb.srv.Shutdown(ctx)
}

// OpenBrowser opens url in the system's default browser.
func OpenBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// Login runs the browser sign-in and saves the account as the active one. It
// returns the account and whether this was its first sign-in (its client ID was
// just issued).
func (s *Store) Login(ctx context.Context, opt LoginOptions) (*Account, bool, error) {
	hostID, err := s.HostID()
	if err != nil {
		return nil, false, err
	}
	var existing *Account
	if !opt.NewAccount {
		if existing, err = s.Active(); err != nil {
			return nil, false, err
		}
	}
	reauth := existing != nil && existing.ClientID != ""
	clientID := DynamicClientID
	if reauth {
		clientID = existing.ClientID
	}
	verifier := randToken(32)
	state, nonce := randToken(32), randToken(32)
	port := opt.Port
	if port == 0 {
		port = DefaultPort
	}
	cb, err := startCallback(state, port)
	if err != nil {
		return nil, false, authErr("cannot listen for the sign-in callback (%v)", err)
	}
	result, err := func() (map[string]string, error) {
		defer cb.close()
		sum := sha256.Sum256([]byte(verifier))
		params := url.Values{
			"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {cb.redirectURI()},
			"scope": {Scope}, "resource": {Resource}, "state": {state}, "nonce": {nonce},
			"code_challenge": {b64url(sum[:])}, "code_challenge_method": {"S256"}, "ext_agent_host_id": {hostID},
		}
		if reauth {
			if existing.Email != "" {
				params.Set("login_hint", existing.Email)
			}
		} else {
			params.Set("agent_name_hint", AgentName) // first registration only
		}
		link := Base() + "/api/accounts/authorize?" + params.Encode()
		notify := opt.Notify
		if notify == nil {
			notify = func(m string) { fmt.Fprintln(os.Stdout, m) }
		}
		if opt.Ready != nil {
			opt.Ready(cb.redirectURI())
		}
		notify("Continue with ChatGPT in your browser. If it does not open, visit:\n" + link)
		if !opt.NoBrowser {
			open := opt.OpenBrowser
			if open == nil {
				open = OpenBrowser
			}
			_ = open(link) // the link was printed; a browser that fails to open is not fatal
		}
		timeout := opt.Timeout
		if timeout == 0 {
			timeout = 10 * time.Minute
		}
		select {
		case q := <-cb.result:
			return q, nil
		case <-time.After(timeout):
			return nil, authErr("timed out waiting for the browser sign-in")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}()
	if err != nil {
		return nil, false, err
	}
	if e := result["error"]; e != "" {
		return nil, false, authErr("ChatGPT sign-in was not completed (%s)", e)
	}
	issued := result["client_id"]
	if reauth {
		if issued != "" && issued != clientID {
			return nil, false, authErr("the callback returned a different client ID than this registration; not saved")
		}
		issued = clientID
	} else if issued == "" || issued == DynamicClientID {
		return nil, false, authErr("registration incomplete: the callback did not contain an issued client ID")
	}
	tok, status, body, err := s.postForm(ctx, Base()+"/api/accounts/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {issued}, "code": {result["code"]},
		"code_verifier": {verifier}, "redirect_uri": {cb.redirectURI()}, "resource": {Resource}})
	if err != nil {
		return nil, false, authErr("code exchange failed (%v); run `freehand login` again", err)
	}
	if status >= 400 {
		return nil, false, authErr("code exchange failed (HTTP %d, %s); run `freehand login` again",
			status, orStr(ErrorCode(body), "no error code"))
	}
	if !truthy(tok.Get("id_token")) {
		return nil, false, authErr("token response did not contain an ID token")
	}
	claims, err := s.checkIDToken(tok.Get("id_token").String(), issued, nonce)
	if err != nil {
		return nil, false, err
	}
	sub := claims["sub"].(string)
	if reauth && existing.Subject != "" && sub != existing.Subject {
		return nil, false, authErr("signed in as a different account; use `freehand login --new-account` to add it")
	}
	return s.saveLogin(claims, issued, hostID, tok)
}

// Logout revokes the active account's refresh token, then clears its tokens,
// keeping the issued client ID and the host ID. It reports whether revocation was
// confirmed.
func (s *Store) Logout(ctx context.Context) (bool, error) {
	acct, err := s.Active()
	if err != nil {
		return false, err
	}
	if acct == nil || acct.RefreshToken == "" {
		return true, nil
	}
	revoked := false
	for attempt := 0; attempt < 3; attempt++ {
		retry := true
		disc, status, _, err := s.getJSON(ctx, Base()+"/.well-known/openid-configuration", "")
		endpoint := disc.Get("revocation_endpoint").String()
		switch {
		case err != nil:
		case status >= 400:
			retry = status >= 500
		case endpoint == "":
		default:
			_, status, _, err = s.postForm(ctx, endpoint, url.Values{"token": {acct.RefreshToken},
				"token_type_hint": {"refresh_token"}, "client_id": {acct.ClientID}})
			if err == nil && status < 400 {
				revoked = true
			}
			retry = err != nil || status >= 500
		}
		if revoked || !retry {
			break
		}
		s.sleep(time.Duration(attempt+1) * time.Second)
	}
	err = s.withLock(func() error {
		raw, err := s.load()
		if err != nil {
			return err
		}
		p := activePath(raw)
		if p == "" || !gjson.GetBytes(raw, p).IsObject() {
			return nil
		}
		if raw, err = clearTokens(raw, p); err != nil {
			return err
		}
		return s.save(raw)
	})
	return revoked, err
}

// saveLogin stores the signed-in account and makes it the active one.
func (s *Store) saveLogin(claims map[string]any, issued, hostID string, tok gjson.Result) (*Account, bool, error) {
	sub, _ := claims["sub"].(string)
	var acct *Account
	var first bool
	err := s.withLock(func() error {
		raw, err := s.load()
		if err != nil {
			return err
		}
		path := "accounts." + esc(sub)
		acctRaw := []byte("{}")
		if r := gjson.GetBytes(raw, path); r.IsObject() {
			acctRaw = []byte(r.Raw)
		}
		first = gjson.GetBytes(acctRaw, "client_id").String() == ""
		email, _ := json.Marshal(claims["email"])
		iss, _ := json.Marshal(claims["iss"])
		for _, kv := range [][2]string{
			{"subject", jsonStr(sub)}, {"email", string(email)}, {"issuer", string(iss)},
			{"client_id", jsonStr(issued)}, {"ext_agent_host_id", jsonStr(hostID)},
		} {
			if acctRaw, err = sjson.SetRawBytes(acctRaw, kv[0], []byte(kv[1])); err != nil {
				return err
			}
		}
		if acctRaw, err = s.applyTokenResponse(acctRaw, tok); err != nil {
			return err
		}
		if raw, err = sjson.SetRawBytes(raw, path, acctRaw); err != nil {
			return err
		}
		if raw, err = sjson.SetBytes(raw, "active", sub); err != nil {
			return err
		}
		acct = parseAccount(gjson.ParseBytes(acctRaw))
		return s.save(raw)
	})
	if err != nil {
		return nil, false, err
	}
	return acct, first, nil
}

func (s *Store) getJSON(ctx context.Context, endpoint, token string) (gjson.Result, int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return gjson.Result{}, 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return s.do(req)
}

// Model is one entry of a model listing.
type Model struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ListModels lists the models token may use, in the server's order. A plan sign-in
// answers {"models": [...]} with slug, display_name and visibility (only "list" is
// shown); an API key answers {"data": [{"id": ...}]}. apiBase "" means Resource.
func (s *Store) ListModels(ctx context.Context, token, apiBase string) ([]Model, error) {
	if apiBase == "" {
		apiBase = Resource
	}
	data, status, _, err := s.getJSON(ctx, strings.TrimRight(apiBase, "/")+"/models", token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("listing models failed (HTTP %d)", status)
	}
	var out []Model
	if m := data.Get("models"); m.IsArray() {
		for _, e := range m.Array() {
			vis := e.Get("visibility")
			slug := e.Get("slug").String()
			if (vis.Exists() && vis.String() != "list") || slug == "" {
				continue
			}
			out = append(out, Model{Slug: slug, Name: orStr(e.Get("display_name").String(), slug)})
		}
		return out, nil
	}
	for _, e := range data.Get("data").Array() {
		if id := e.Get("id").String(); id != "" {
			out = append(out, Model{Slug: id, Name: id})
		}
	}
	return out, nil
}
