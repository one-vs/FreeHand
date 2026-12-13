package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// The shared client offers only http/1.1 in TLS (ALPN), so a TLS server that
// can speak HTTP/2 answers it in HTTP/1.1. The request goes through a copy of
// the shared transport that also trusts the test server's certificate; the
// shared client itself is not changed.
func TestSharedClientTalksToAnHTTP2Server(t *testing.T) {
	var (
		mu     sync.Mutex
		protos []string
		alpn   []string
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		protos = append(protos, r.Proto)
		alpn = append(alpn, r.TLS.NegotiatedProtocol)
		mu.Unlock()
		chatOK(w, r)
	}))
	// Like a public API server: HTTP/2 preferred, HTTP/1.1 accepted.
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()

	shared := SharedClient().Transport.(*http.Transport)
	tr := shared.Clone()
	defer tr.CloseIdleConnections()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr.TLSClientConfig.RootCAs = pool

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p := NewChat()
	p.Client = &http.Client{Transport: tr}
	resp, err := p.Call(ctx, chatRequest(t, srv.URL, map[string]any{"request_max_retries": 0, "stream_max_retries": 0}), nil)
	if err != nil {
		t.Fatalf("call to an HTTP/2-capable TLS server: %v", err)
	}
	if got := gjson.GetBytes(resp.Output, "content").String(); got != "ok" {
		t.Errorf("reply %s, want content %q", resp.Output, "ok")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(protos) != 1 || protos[0] != "HTTP/1.1" || alpn[0] != "http/1.1" {
		t.Errorf("server saw protocols %q, ALPN %q; want one HTTP/1.1 request with ALPN http/1.1", protos, alpn)
	}
	if got := shared.TLSClientConfig.NextProtos; !slices.Equal(got, []string{"http/1.1"}) {
		t.Errorf("shared client offers ALPN %q, want [http/1.1]", got)
	}
}
