package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Vertex AI takes no API key: requests carry an access token from the person's
// Google sign-in (Application Default Credentials). Supported sources: the file
// `gcloud auth application-default login` writes (authorized_user), a service
// account key file (service_account), and the metadata server of a Google machine.

// GoogleLogin is what to tell the person when there is no Google sign-in.
const GoogleLogin = "Not signed in to Google Cloud. Run `gcloud auth application-default login`."

// GoogleScope is the scope Vertex AI tokens are requested with.
const GoogleScope = "https://www.googleapis.com/auth/cloud-platform"

const (
	googleTokenURI = "https://oauth2.googleapis.com/token"
	// googleRefreshMargin: a token this close to expiry is refreshed first.
	googleRefreshMargin = 225 * time.Second
	metadataHostDefault = "metadata.google.internal"
)

// GoogleCredentialsFile is where Application Default Credentials are kept on this
// machine: $GOOGLE_APPLICATION_CREDENTIALS as named (existing or not), else the
// gcloud file when it exists, else "".
func GoogleCredentialsFile() string {
	if named := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); named != "" {
		return expandUser(named)
	}
	var root string
	if runtime.GOOS == "windows" {
		appdata := os.Getenv("APPDATA")
		if appdata == "" {
			h, _ := os.UserHomeDir()
			appdata = filepath.Join(h, "AppData", "Roaming")
		}
		root = filepath.Join(appdata, "gcloud")
	} else if root = os.Getenv("CLOUDSDK_CONFIG"); root == "" {
		h, _ := os.UserHomeDir()
		root = filepath.Join(h, ".config", "gcloud")
	}
	found := filepath.Join(root, "application_default_credentials.json")
	if isFile(found) {
		return found
	}
	return ""
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// GoogleProblem says, in words for the person, why there is no Google sign-in to
// use; "" when there seems to be one. It reads files only: whether the sign-in
// still works is learned when a token is asked for.
func GoogleProblem() string {
	f := GoogleCredentialsFile()
	if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" && !isFile(f) {
		return fmt.Sprintf("GOOGLE_APPLICATION_CREDENTIALS names %s, which does not exist.", f)
	}
	if f == "" {
		return GoogleLogin
	}
	return ""
}

// googleSource is one loaded credential and its current token.
type googleSource struct {
	kind   string // authorized_user, service_account, metadata
	file   gjson.Result
	key    *rsa.PrivateKey
	token  string
	expiry time.Time
}

var (
	googleMu     sync.Mutex
	googleCached *googleSource
	// googleHTTP is the client for Google's token endpoints.
	googleHTTP = &http.Client{Timeout: 60 * time.Second}
	googleNow  = time.Now
)

// GoogleToken is an access token from the Google sign-in, refreshed when it is
// about to expire or when force is set (the service refused the last one). The
// error matches ErrNeedLogin when there is no sign-in to use or it was revoked;
// otherwise Google could not be reached, which is worth retrying.
func GoogleToken(ctx context.Context, force bool) (string, error) {
	googleMu.Lock()
	defer googleMu.Unlock()
	if googleCached == nil {
		src, err := loadGoogle(ctx)
		if err != nil {
			return "", err
		}
		googleCached = src
	}
	src := googleCached
	if force || src.token == "" || !googleNow().Add(googleRefreshMargin).Before(src.expiry) {
		if err := src.refresh(ctx); err != nil {
			var ge *googleRefreshError
			if errors.As(err, &ge) {
				googleCached = nil // read it again once the person renews it
				return "", needLogin("The Google sign-in could not be refreshed (%s). Run "+
					"`gcloud auth application-default login`.", ge.msg)
			}
			return "", authErr("Google's sign-in service could not be reached: %v", err)
		}
	}
	return src.token, nil
}

// resetGoogle forgets the cached credential.
func resetGoogle() {
	googleMu.Lock()
	googleCached = nil
	googleMu.Unlock()
}

func loadGoogle(ctx context.Context) (*googleSource, error) {
	path := GoogleCredentialsFile()
	if path == "" {
		if metadataAvailable(ctx) {
			return &googleSource{kind: "metadata"}, nil
		}
		return nil, needLogin("%s", GoogleLogin)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, needLogin("%s", GoogleLogin)
	}
	if !gjson.ValidBytes(raw) {
		return nil, needLogin("The Google credentials file %s is not valid JSON. %s", path, GoogleLogin)
	}
	file := gjson.ParseBytes(raw)
	src := &googleSource{kind: file.Get("type").String(), file: file}
	switch src.kind {
	case "authorized_user":
		if file.Get("refresh_token").String() == "" || file.Get("client_id").String() == "" {
			return nil, needLogin("The Google credentials file %s is incomplete. %s", path, GoogleLogin)
		}
	case "service_account":
		key, err := parseRSAKey(file.Get("private_key").String())
		if err != nil || file.Get("client_email").String() == "" {
			return nil, needLogin("The service account file %s has no usable private key.", path)
		}
		src.key = key
	default:
		return nil, needLogin("The Google credentials in %s are of type %q, which is not supported; "+
			"use `gcloud auth application-default login` or a service account key.", path, src.kind)
	}
	return src, nil
}

func parseRSAKey(p string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(p))
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("not an RSA key")
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

// googleRefreshError is a refusal by the token endpoint: the sign-in is unusable.
type googleRefreshError struct{ msg string }

func (e *googleRefreshError) Error() string { return e.msg }

func (g *googleSource) tokenURI() string {
	if u := g.file.Get("token_uri").String(); u != "" {
		return u
	}
	return googleTokenURI
}

func (g *googleSource) refresh(ctx context.Context) error {
	var req *http.Request
	var err error
	switch g.kind {
	case "metadata":
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, metadataURL(
			"/computeMetadata/v1/instance/service-accounts/default/token?scopes="+url.QueryEscape(GoogleScope)), nil)
		if err == nil {
			req.Header.Set("Metadata-Flavor", "Google")
		}
	case "authorized_user":
		req, err = formRequest(ctx, g.tokenURI(), url.Values{
			"grant_type": {"refresh_token"}, "client_id": {g.file.Get("client_id").String()},
			"client_secret": {g.file.Get("client_secret").String()},
			"refresh_token": {g.file.Get("refresh_token").String()}})
	case "service_account":
		var assertion string
		if assertion, err = g.assertion(); err == nil {
			req, err = formRequest(ctx, g.tokenURI(), url.Values{
				"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}})
		}
	}
	if err != nil {
		return err
	}
	resp, err := googleHTTP.Do(req)
	if err != nil {
		return transportErr(err)
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   float64 `json:"expires_in"`
		Error       string  `json:"error"`
		Description string  `json:"error_description"`
	}
	decErr := json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode >= 500 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(body.Error + ": " + body.Description)
		if body.Error == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &googleRefreshError{msg: strings.TrimSuffix(msg, ":")}
	}
	if decErr != nil || body.AccessToken == "" {
		return &googleRefreshError{msg: "no access token in the response"}
	}
	g.token = body.AccessToken
	if body.ExpiresIn <= 0 {
		body.ExpiresIn = 3600
	}
	g.expiry = googleNow().Add(time.Duration(body.ExpiresIn * float64(time.Second)))
	return nil
}

func formRequest(ctx context.Context, endpoint string, v url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(v.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req, err
}

// assertion is the signed JWT a service account exchanges for an access token.
func (g *googleSource) assertion() (string, error) {
	now := googleNow().Unix()
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if kid := g.file.Get("private_key_id").String(); kid != "" {
		header["kid"] = kid
	}
	claims := map[string]any{"iss": g.file.Get("client_email").String(), "scope": GoogleScope,
		"aud": g.tokenURI(), "iat": now, "exp": now + 3600}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	signing := b64url(h) + "." + b64url(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, g.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64url(sig), nil
}

func metadataURL(path string) string {
	host := os.Getenv("GCE_METADATA_HOST")
	if host == "" {
		host = metadataHostDefault
	}
	return "http://" + host + path
}

// metadataAvailable reports whether this is a Google machine with a metadata server.
func metadataAvailable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL("/computeMetadata/v1/"), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := googleHTTP.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.Header.Get("Metadata-Flavor") == "Google"
}
