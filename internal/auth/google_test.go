package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeGoogle struct {
	srv    *httptest.Server
	mu     sync.Mutex
	forms  []map[string]string
	status int
	n      int
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	g := &fakeGoogle{status: 200}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/computeMetadata/") {
			if r.Header.Get("Metadata-Flavor") != "Google" {
				w.WriteHeader(403)
				return
			}
			w.Header().Set("Metadata-Flavor", "Google")
			if !strings.HasSuffix(r.URL.Path, "/token") {
				return
			}
		}
		_ = r.ParseForm()
		f := map[string]string{}
		for k := range r.PostForm {
			f[k] = r.PostForm.Get(k)
		}
		g.forms = append(g.forms, f)
		if g.status != 200 {
			w.WriteHeader(g.status)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
			return
		}
		g.n++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ya29." + string(rune('a'+g.n-1)), "expires_in": 3599})
	}))
	t.Cleanup(g.srv.Close)
	t.Cleanup(resetGoogle)
	resetGoogle()
	return g
}

func writeCreds(t *testing.T, v map[string]any) string {
	p := filepath.Join(t.TempDir(), "adc.json")
	b, _ := json.Marshal(v)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", p)
	return p
}

func TestGoogleAuthorizedUser(t *testing.T) {
	g := newFakeGoogle(t)
	writeCreds(t, map[string]any{"type": "authorized_user", "client_id": "cid", "client_secret": "sec",
		"refresh_token": "1//rt", "token_uri": g.srv.URL + "/token"})
	if p := GoogleProblem(); p != "" {
		t.Fatalf("problem: %s", p)
	}
	ctx := context.Background()
	tok, err := GoogleToken(ctx, false)
	if err != nil || tok != "ya29.a" {
		t.Fatalf("%q %v", tok, err)
	}
	if f := g.forms[0]; f["grant_type"] != "refresh_token" || f["refresh_token"] != "1//rt" || f["client_secret"] != "sec" {
		t.Fatalf("form %v", f)
	}
	if tok, _ = GoogleToken(ctx, false); tok != "ya29.a" || len(g.forms) != 1 {
		t.Fatal("valid token refreshed again")
	}
	if tok, _ = GoogleToken(ctx, true); tok != "ya29.b" {
		t.Fatalf("forced: %q", tok)
	}
	// Near expiry: refreshed.
	googleNow = func() time.Time { return time.Now().Add(3500 * time.Second) }
	defer func() { googleNow = time.Now }()
	if tok, _ = GoogleToken(ctx, false); tok != "ya29.c" {
		t.Fatalf("near expiry: %q", tok)
	}
	// Revoked: NeedLogin, and the file is read again next time.
	g.mu.Lock()
	g.status = 400
	g.mu.Unlock()
	_, err = GoogleToken(ctx, true)
	if !errors.Is(err, ErrNeedLogin) || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("revoked: %v", err)
	}
	if googleCached != nil {
		t.Fatal("cache kept after a refused refresh")
	}
	// Server trouble: temporary.
	g.mu.Lock()
	g.status = 503
	g.mu.Unlock()
	if _, err = GoogleToken(ctx, false); err == nil || errors.Is(err, ErrNeedLogin) {
		t.Fatalf("503: %v", err)
	}
}

func TestGoogleServiceAccount(t *testing.T) {
	g := newFakeGoogle(t)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	writeCreds(t, map[string]any{"type": "service_account", "client_email": "sa@p.iam.gserviceaccount.com",
		"private_key_id": "kid1", "private_key": pemKey, "token_uri": g.srv.URL + "/token"})
	tok, err := GoogleToken(context.Background(), false)
	if err != nil || tok != "ya29.a" {
		t.Fatalf("%q %v", tok, err)
	}
	f := g.forms[0]
	if f["grant_type"] != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		t.Fatalf("form %v", f)
	}
	parts := strings.Split(f["assertion"], ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	var hdr map[string]string
	var claims map[string]any
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(h, &hdr)
	_ = json.Unmarshal(c, &claims)
	if hdr["alg"] != "RS256" || hdr["kid"] != "kid1" || claims["iss"] != "sa@p.iam.gserviceaccount.com" ||
		claims["aud"] != g.srv.URL+"/token" || claims["scope"] != GoogleScope ||
		claims["exp"].(float64)-claims["iat"].(float64) != 3600 {
		t.Fatalf("jwt %v %v", hdr, claims)
	}
}

func TestGoogleMetadata(t *testing.T) {
	g := newFakeGoogle(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("CLOUDSDK_CONFIG", t.TempDir())
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(g.srv.URL, "http://"))
	if p := GoogleProblem(); p != GoogleLogin {
		t.Fatalf("problem: %q", p)
	}
	tok, err := GoogleToken(context.Background(), false)
	if err != nil || tok != "ya29.a" {
		t.Fatalf("%q %v", tok, err)
	}
}

func TestGoogleMissing(t *testing.T) {
	newFakeGoogle(t)
	missing := filepath.Join(t.TempDir(), "none.json")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", missing)
	if p := GoogleProblem(); !strings.Contains(p, "which does not exist") {
		t.Fatalf("problem: %q", p)
	}
	if _, err := GoogleToken(context.Background(), false); !errors.Is(err, ErrNeedLogin) {
		t.Fatal(err)
	}
	writeCreds(t, map[string]any{"type": "external_account"})
	if _, err := GoogleToken(context.Background(), false); !errors.Is(err, ErrNeedLogin) || !strings.Contains(err.Error(), "not supported") {
		t.Fatal(err)
	}
	// gcloud's own file is found under CLOUDSDK_CONFIG / APPDATA.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	dir := t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", dir)
	t.Setenv("APPDATA", dir)
	sub := dir
	if filepath.Separator == '\\' {
		sub = filepath.Join(dir, "gcloud")
	}
	_ = os.MkdirAll(sub, 0o700)
	want := filepath.Join(sub, "application_default_credentials.json")
	_ = os.WriteFile(want, []byte("{}"), 0o600)
	if got := GoogleCredentialsFile(); got != want {
		t.Fatalf("found %q, want %q", got, want)
	}
}
