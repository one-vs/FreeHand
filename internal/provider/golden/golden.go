// Package golden loads the recorded model-API exchanges under testdata/golden,
// replays a scenario's replies from a local test server, and compares candidate
// JSON with the recorded files after the same normalization the recordings had
// (volatile keys, paths, ports, durations, 32-hex ids). It knows no API format:
// request bodies, replies and transcripts are raw JSON.
package golden

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/one-vs/freehand-go/internal/home"
)

// Root finds testdata/golden by walking up from the working directory to go.mod.
func Root() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "testdata", "golden"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("golden: go.mod not found above the working directory")
		}
		dir = parent
	}
}

// Scenario is one recorded scenario directory.
type Scenario struct {
	Name      string
	Dir       string
	Exchanges []Exchange // HTTP exchanges in request order (WebSocket scenarios have none)
}

// Exchange is one recorded HTTP request and the fake's reply.
type Exchange struct {
	N       int             // 1-based request number
	Body    json.RawMessage // requests/NNN.json
	Path    string          // from requests/NNN.http.json
	Headers map[string]string
	Reply   Reply // responses/NNN.json
}

// Reply is what the fake answered: a JSON body or SSE events.
type Reply struct {
	Status      int             `json:"status"`
	ContentType string          `json:"content_type"`
	Body        json.RawMessage `json:"body,omitempty"`
	SSE         []SSEEvent      `json:"sse,omitempty"`
}

// SSEEvent is one server-sent event; Data is a JSON value (a string is sent as its
// text, anything else as JSON).
type SSEEvent struct {
	Event *string         `json:"event"`
	Data  json.RawMessage `json:"data"`
}

// Scenarios lists the scenario directories under root.
func Scenarios(root string) ([]string, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			if _, err := os.Stat(filepath.Join(root, e.Name(), "scenario.json")); err == nil {
				out = append(out, e.Name())
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// Load reads a scenario's HTTP exchanges.
func Load(root, name string) (*Scenario, error) {
	sc := &Scenario{Name: name, Dir: filepath.Join(root, name)}
	for n := 1; ; n++ {
		base := filepath.Join(sc.Dir, "requests", fmt.Sprintf("%03d", n))
		body, err := os.ReadFile(base + ".json")
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, err
		}
		ex := Exchange{N: n, Body: body}
		if meta, err := os.ReadFile(base + ".http.json"); err == nil {
			var m struct {
				Path    string            `json:"path"`
				Headers map[string]string `json:"headers"`
			}
			if err := json.Unmarshal(meta, &m); err != nil {
				return nil, fmt.Errorf("%s.http.json: %w", base, err)
			}
			ex.Path, ex.Headers = m.Path, m.Headers
		}
		rep, err := os.ReadFile(filepath.Join(sc.Dir, "responses", fmt.Sprintf("%03d.json", n)))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(rep, &ex.Reply); err != nil {
			return nil, fmt.Errorf("responses/%03d.json: %w", n, err)
		}
		sc.Exchanges = append(sc.Exchanges, ex)
	}
	return sc, nil
}

// ReadJSON reads a file of the scenario (relative path) as raw JSON.
func (s *Scenario) ReadJSON(rel string) (json.RawMessage, error) {
	return os.ReadFile(filepath.Join(s.Dir, filepath.FromSlash(rel)))
}

// Write sends the reply on w.
func (r Reply) Write(w http.ResponseWriter) {
	ct := r.ContentType
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	if r.SSE == nil {
		w.WriteHeader(r.Status)
		var s string
		if json.Unmarshal(r.Body, &s) == nil {
			_, _ = io.WriteString(w, s)
		} else {
			_, _ = w.Write(r.Body)
		}
		return
	}
	w.WriteHeader(r.Status)
	fl, _ := w.(http.Flusher)
	for _, ev := range r.SSE {
		var b bytes.Buffer
		if ev.Event != nil {
			fmt.Fprintf(&b, "event: %s\n", *ev.Event)
		}
		var s string
		if json.Unmarshal(ev.Data, &s) == nil {
			fmt.Fprintf(&b, "data: %s\n\n", s)
		} else {
			var c bytes.Buffer
			_ = json.Compact(&c, ev.Data)
			fmt.Fprintf(&b, "data: %s\n\n", c.Bytes())
		}
		_, _ = w.Write(b.Bytes())
		if fl != nil {
			fl.Flush()
		}
	}
}

// Recorded is one request the replay server received.
type Recorded struct {
	Path   string
	Header http.Header
	Body   []byte
}

// Server replays replies in order: the Nth request gets replies[N-1] (or a 500 when
// the script has run out). Close it with t.Cleanup (done for you).
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	replies  []Reply
	received []Recorded
}

// NewServer starts a replay server.
func NewServer(t testing.TB, replies ...Reply) *Server {
	s := &Server{replies: replies}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	n := len(s.received)
	s.received = append(s.received, Recorded{Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
	var rep *Reply
	if n < len(s.replies) {
		rep = &s.replies[n]
	}
	s.mu.Unlock()
	if rep == nil {
		http.Error(w, `{"error": {"message": "script exhausted"}}`, http.StatusInternalServerError)
		return
	}
	rep.Write(w)
}

// Received returns the requests received so far.
func (s *Server) Received() []Recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Recorded(nil), s.received...)
}

// VolatileKeys are replaced by "<key>" wherever they occur with a non-null value.
var VolatileKeys = map[string]bool{"ts": true, "t0": true, "t1": true, "time": true, "started": true, "ended": true,
	"session_id": true, "src_hash": true, "transcript_sha": true, "sha": true, "duration_s": true, "latency_s": true,
	"model_latency_s": true, "elapsed_s": true, "wall_s": true, "mtime": true}

// Masks are the run-specific strings to replace (empty ones are skipped).
type Masks struct {
	Session, Work, Tmp, Ref string
}

var stringMasks = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?:http|ws)://127\.0\.0\.1:\d+`), "<API>"},
	{regexp.MustCompile(`\d+\.\d min elapsed`), "<ELAPSED> min elapsed"},
	{regexp.MustCompile(`\[exit (-?\d+), \d+\.\ds\]`), "[exit ${1}, <DUR>s]"},
	{regexp.MustCompile(`\b[0-9a-f]{32}\b`), "<HEX32>"},
	{regexp.MustCompile(`(compaction-\d{4}-)[0-9a-f]{8}\.json`), "${1}<RAND8>.json"},
}

// String applies the string masks.
func (m Masks) String(s string) string {
	for _, p := range [][2]string{{m.Session, "<SESSION>"}, {m.Work, "<WORK>"}, {m.Tmp, "<TMP>"}, {m.Ref, "<REF>"}} {
		if p[0] != "" {
			s = strings.ReplaceAll(s, p[0], p[1])
		}
	}
	for _, x := range stringMasks {
		s = x.re.ReplaceAllString(s, x.repl)
	}
	return s
}

// MaskKey is how recorded headers show a key: "<KEY:" + its last 4 characters + ">".
func MaskKey(key string) string {
	if len(key) > 4 {
		key = key[len(key)-4:]
	}
	return "<KEY:" + key + ">"
}

// Normalize applies the masks to every string and volatile key of a JSON document,
// keeping key order and number literals.
func (m Masks) Normalize(raw []byte) ([]byte, error) {
	v, err := parse(raw)
	if err != nil {
		return nil, err
	}
	return v.walk(m, "").encode(), nil
}

// Equal reports whether two JSON documents are equal as values (object key order
// ignored, numbers compared by literal). diff describes the first difference.
func Equal(a, b []byte) (ok bool, diff string) { return compare(a, b, false) }

// EqualOrdered is Equal that also requires the same key order.
func EqualOrdered(a, b []byte) (ok bool, diff string) { return compare(a, b, true) }

func compare(a, b []byte, ordered bool) (bool, string) {
	va, err := parse(a)
	if err != nil {
		return false, "left: " + err.Error()
	}
	vb, err := parse(b)
	if err != nil {
		return false, "right: " + err.Error()
	}
	if d := va.diff(vb, "$", ordered); d != "" {
		return false, d
	}
	return true, ""
}

// Pretty lays a document out for failure messages.
func Pretty(raw []byte) string {
	b, err := home.FormatJSON(raw, false)
	if err != nil {
		return string(raw)
	}
	return string(b)
}
