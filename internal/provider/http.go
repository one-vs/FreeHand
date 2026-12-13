package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tidwall/gjson"
)

// DefaultClient sends every request unless a provider is given another one. It
// is SharedClient(): the proxy from the environment, a connection pool sized for
// many concurrent agents, and no overall timeout (the idle timeout bounds each
// wait instead).
var DefaultClient = SharedClient()

// SharedPoolSize is the number of connections SharedClient keeps per host.
const SharedPoolSize = 32

var (
	sharedOnce   sync.Once
	sharedClient *http.Client
)

// SharedClient returns the process-wide client meant to be shared by every
// provider and agent. It speaks HTTP/1.1 with keep-alive and keeps up to
// SharedPoolSize connections per host, idle and active, so concurrent streams
// to one local engine each get their own connection. Cancelling a request's
// context closes its connection. Over TLS it offers only "http/1.1" in ALPN,
// so a server that can speak HTTP/2 answers in HTTP/1.1.
func SharedClient() *http.Client {
	sharedOnce.Do(func() {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ForceAttemptHTTP2 = false
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		if t.TLSClientConfig == nil {
			t.TLSClientConfig = &tls.Config{}
		}
		t.TLSClientConfig.NextProtos = []string{"http/1.1"}
		t.MaxIdleConns = 4 * SharedPoolSize
		t.MaxIdleConnsPerHost = SharedPoolSize
		t.MaxConnsPerHost = SharedPoolSize
		t.DisableKeepAlives = false
		sharedClient = &http.Client{Transport: t}
	})
	return sharedClient
}

// netError is a transport failure of one attempt.
type netError struct {
	err      error
	timeout  bool // nothing arrived within the idle timeout
	connFail bool // no connection: refused, DNS, unreachable, reset
	refused  bool
	cert     bool // the certificate did not verify
}

func (e *netError) Error() string { return connectionProblem(e) }
func (e *netError) Unwrap() error { return e.err }

// classify turns a transport error into a *netError.
func classify(err error, timedOut bool) *netError {
	ne := &netError{err: err, timeout: timedOut}
	if timedOut {
		return ne
	}
	var dnsErr *net.DNSError
	var certErr *x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invErr x509.CertificateInvalidError
	msg := strings.ToLower(err.Error())
	switch {
	case errors.As(err, &certErr), errors.As(err, &hostErr), errors.As(err, &invErr):
		ne.cert = true
	case errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "actively refused"):
		ne.connFail, ne.refused = true, true
	case errors.As(err, &dnsErr):
		ne.connFail = true
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE),
		errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETDOWN),
		strings.Contains(msg, "connection reset"), strings.Contains(msg, "forcibly closed"),
		strings.Contains(msg, "unreachable"), strings.Contains(msg, "broken pipe"):
		ne.connFail = true
	default:
		var t interface{ Timeout() bool }
		if errors.As(err, &t) && t.Timeout() {
			ne.timeout = true
		}
	}
	return ne
}

// connectionProblem says what went wrong with a connection, in words.
func connectionProblem(err error) string {
	if err == nil {
		return "no answer"
	}
	if errors.Is(err, ErrStreamInterrupted) {
		return "the connection was cut before the reply was finished"
	}
	var ne *netError
	if !errors.As(err, &ne) {
		return err.Error()
	}
	var dnsErr *net.DNSError
	switch {
	case ne.timeout:
		return "the service did not answer in time"
	case ne.refused:
		return "the connection was refused (is the service running at that address?)"
	case errors.As(ne.err, &dnsErr):
		return "the service's address could not be found (DNS); check the network or api_base"
	case ne.connFail:
		return fmt.Sprintf("the connection failed (%s)", innerError(ne.err))
	}
	return "could not reach the service: " + innerError(ne.err)
}

func innerError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// isLocalHost: an address on this machine.
func isLocalHost(apiBase string) bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "::1" || h == "0.0.0.0" || strings.HasPrefix(h, "127.")
}

// attemptState is shared by one attempt and the retry loop.
type attemptState struct {
	started bool // response headers arrived
}

// idleWatch cancels a request when nothing arrives for the idle timeout.
type idleWatch struct {
	mu       sync.Mutex
	t        *time.Timer
	d        time.Duration
	timedOut bool
}

func newIdleWatch(d time.Duration, cancel context.CancelFunc) *idleWatch {
	w := &idleWatch{d: d}
	w.t = time.AfterFunc(d, func() {
		w.mu.Lock()
		w.timedOut = true
		w.mu.Unlock()
		cancel()
	})
	return w
}

func (w *idleWatch) reset() { w.t.Reset(w.d) }
func (w *idleWatch) stop()  { w.t.Stop() }
func (w *idleWatch) expired() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.timedOut
}

// idleBody restarts the idle timer whenever bytes arrive.
type idleBody struct {
	r io.Reader
	w *idleWatch
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.w.reset()
	}
	return n, err
}

// exchange is one HTTP POST of a JSON body.
type exchange struct {
	client    *http.Client
	url       string
	header    http.Header
	body      []byte
	stream    bool          // the body asked for a stream
	idle      time.Duration // stream_idle_timeout_ms
	userAgent string
	// readStream assembles a streamed reply; fromJSON a non-streamed one.
	readStream func(*SSEReader) (*Response, error)
	fromJSON   func([]byte) (*Response, error)
}

// post sends the request and reads the reply. Errors: *HTTPError (status >= 300),
// *StreamFailure, an ErrStreamInterrupted error (the reply broke or ended early),
// *netError (no reply), *unreadableError, or ctx.Err().
func (x *exchange) post(ctx context.Context, st *attemptState) (*Response, error) {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := newIdleWatch(x.idle, cancel)
	defer w.stop()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, x.url, bytes.NewReader(x.body))
	if err != nil {
		return nil, &netError{err: err}
	}
	for k, v := range x.header {
		req.Header[k] = v
	}
	if req.Header.Get("User-Agent") == "" {
		ua := x.userAgent
		if ua == "" {
			ua = "freehand"
		}
		req.Header.Set("User-Agent", ua)
	}
	client := x.client
	if client == nil {
		client = DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, classify(err, w.expired())
	}
	defer resp.Body.Close()
	st.started = true
	w.reset()
	body := &idleBody{r: resp.Body, w: w}
	// failed maps a read error after the headers arrived.
	failed := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var sf *StreamFailure
		var ue *unreadableError
		if errors.As(err, &sf) || errors.As(err, &ue) || errors.Is(err, ErrStreamInterrupted) {
			if sf != nil && sf.RetryAfter == nil {
				sf.RetryAfter = retryAfter(resp.Header, time.Now())
			}
			return err
		}
		return streamInterrupted(connectionProblem(classify(err, w.expired())))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, rerr := io.ReadAll(body)
		if rerr != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &HTTPError{Status: resp.StatusCode, Body: decodeUTF8(data), RetryAfter: retryAfter(resp.Header, time.Now())}
	}
	ctype := resp.Header.Get("Content-Type")
	if strings.Contains(ctype, "event-stream") || (x.stream && !strings.Contains(ctype, "json")) {
		out, err := x.readStream(NewSSEReader(body))
		if err != nil {
			return nil, failed(err)
		}
		return out, nil
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, failed(err)
	}
	out, err := x.fromJSON(data)
	if err != nil {
		return nil, failed(err)
	}
	return out, nil
}

// checkJSONReply validates a non-streamed HTTP 200 body: an "error" member is a
// StreamFailure, a body that complete rejects is an interrupted reply.
func checkJSONReply(data []byte, complete func(json.RawMessage) bool) (json.RawMessage, error) {
	if !json.Valid(data) {
		var v any
		err := json.Unmarshal(data, &v)
		return nil, &unreadableError{err}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, streamInterrupted("the API returned a non-object instead of a response object")
	}
	r := gjson.ParseBytes(trimmed)
	if e := r.Get("error"); truthy(e) {
		errObj := e.Raw
		if !e.IsObject() {
			b, _ := json.Marshal(map[string]string{"message": e.String()})
			errObj = string(b)
		}
		eo := gjson.Parse(errObj)
		code := eo.Get("code").String()
		if !truthy(eo.Get("code")) {
			code = eo.Get("type").String()
		}
		return nil, newStreamFailure(code, `{"error": `+errObj+`}`)
	}
	if !complete(trimmed) {
		return nil, streamInterrupted("the API returned an unfinished response: " + clip(string(trimmed), 500))
	}
	return trimmed, nil
}
