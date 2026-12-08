// Package calltrace keeps a lossless record of what a session sent to the model and
// what came back, cheap enough to keep for every call. The trace lives outside every
// directory the model reads or edits (Dir): it holds the context the model removed.
//
// Two files:
//
//	blobs.jsonl     every distinct JSON value once, keyed by the sha256 of its compact
//	                JSON: {"h": ..., "v": ...}
//	requests.jsonl  per attempt to call the model, a request line and then its outcome:
//	  {"n":7,"kind":"request","ts":...,"turn":5,"frame":h,"key":"input","keep":41,"add":[h,...],
//	   "items":43,"sha":...,"bytes":...}
//	  {"n":7,"kind":"response","ts":...,"ok":true,"latency_s":...,"output":[h,...],"usage":{...}}
//	  {"n":8,"kind":"response","ts":...,"ok":false,"status":429,"error":"<the whole error body>"}
//	                per context edit, the hashes it removed, added and the list after it:
//	  {"kind":"edit","ts":...,"turn":9,"when":"mid-turn","removed":[h,...],"added":[h,...],"after":[...]}
//	                and notes about a request, such as a streamed reasoning summary:
//	  {"n":7,"kind":"summary","ts":...,"text":"**Checking the tests** ..."}
//	A request line may also carry "cache_points": [i, ...].
//
// A request is its frame (everything but the item list) with the item list put back
// under key; the list is the first keep items of the previous request's list followed
// by add. Retries and append-only growth cost a few hashes per call. sha is the sha256
// of the request in compact form (the frame with the items spliced in), bytes the
// size of the body as sent, so Reader.Body can be checked.
package calltrace

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Hole is where the item list sits in a stored frame.
const Hole = "<items>"

// Dir is where the trace of a session rooted at root goes: beside it, never inside.
// A session under $FREEHAND_HOME/sessions/<id> uses $FREEHAND_HOME/trace/<id>;
// anything else a hidden sibling, .<name>.trace.
func Dir(root string) string {
	root = filepath.Clean(root)
	parent := filepath.Dir(root)
	if filepath.Base(parent) == "sessions" {
		return filepath.Join(filepath.Dir(parent), "trace", filepath.Base(root))
	}
	return filepath.Join(parent, "."+filepath.Base(root)+".trace")
}

// Field is one key of a record; records keep their keys in order.
type Field struct {
	Key   string
	Value any // encoded with encoding/json; json.RawMessage is written as is
}

// Trace appends to one trace directory. It is safe for concurrent use.
type Trace struct {
	dir      string
	blobs    string
	requests string

	mu   sync.Mutex
	seen map[string]bool
	n    int
	last []string
	now  func() time.Time
}

// Open opens (creating) the trace in dir and continues its numbering.
func Open(dir string) (*Trace, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	t := &Trace{dir: dir, blobs: filepath.Join(dir, "blobs.jsonl"), requests: filepath.Join(dir, "requests.jsonl"),
		seen: map[string]bool{}, now: time.Now}
	if err := eachLine(t.blobs, func(line []byte) {
		if bytes.HasPrefix(line, []byte(`{"h":"`)) && len(line) >= 70 {
			t.seen[string(line[6:70])] = true
		}
	}); err != nil {
		return nil, err
	}
	if err := eachLine(t.requests, func(line []byte) {
		r := gjson.ParseBytes(line)
		if r.Get("kind").String() == "request" {
			t.n = int(r.Get("n").Int())
			t.last = advance(t.last, int(r.Get("keep").Int()), r.Get("add"))
		}
	}); err != nil {
		return nil, err
	}
	return t, nil
}

func advance(last []string, keep int, add gjson.Result) []string {
	keep = min(max(keep, 0), len(last))
	out := append([]string(nil), last[:keep]...)
	for _, h := range add.Array() {
		out = append(out, h.String())
	}
	return out
}

func eachLine(path string, fn func([]byte)) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<30)
	for sc.Scan() {
		fn(sc.Bytes())
	}
	return sc.Err()
}

// compact is the stored form of a JSON value.
func compact(raw []byte) []byte {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		s, _ := json.Marshal(string(raw))
		return s
	}
	return b.Bytes()
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// put stores a value once and returns its hash. The caller holds mu.
func (t *Trace) put(raw []byte) string {
	text := compact(raw)
	h := sum(text)
	if !t.seen[h] {
		var b bytes.Buffer
		b.WriteString(`{"h":"`)
		b.WriteString(h)
		b.WriteString(`","v":`)
		b.Write(text)
		b.WriteString("}\n")
		if appendFile(t.blobs, b.Bytes()) == nil {
			t.seen[h] = true
		}
	}
	return h
}

// Put stores a value once and returns its hash.
func (t *Trace) Put(raw []byte) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.put(raw)
}

func appendFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (t *Trace) ts() float64 {
	ms := t.now().UnixMilli()
	return float64(ms) / 1000
}

func (t *Trace) write(fields []Field) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		switch v := f.Value.(type) {
		case json.RawMessage:
			if len(v) == 0 {
				b.WriteString("null")
			} else {
				b.Write(compact(v))
			}
		case float64:
			b.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
		default:
			enc, err := json.Marshal(v)
			if err != nil {
				enc = []byte("null")
			}
			b.Write(enc)
		}
	}
	b.WriteString("}\n")
	_ = appendFile(t.requests, b.Bytes())
}

// Request records a request body about to be sent (key names its item list) and
// returns its number for Response.
func (t *Trace) Request(body []byte, key string, turn int, cachePoints []int) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	path := gjsonKey(key)
	list := gjson.GetBytes(body, path)
	var hs []string
	for _, it := range list.Array() {
		hs = append(hs, t.put([]byte(it.Raw)))
	}
	keep := 0
	for keep < min(len(hs), len(t.last)) && hs[keep] == t.last[keep] {
		keep++
	}
	frame, err := sjson.SetBytes(bytes.Clone(body), path, Hole)
	if err != nil {
		frame = body
	}
	t.n++
	add := hs[keep:]
	if add == nil {
		add = []string{}
	}
	fields := []Field{{"n", t.n}, {"kind", "request"}, {"ts", t.ts()}, {"turn", turn}, {"frame", t.put(frame)},
		{"key", key}, {"keep", keep}, {"add", add}, {"items", len(hs)}, {"sha", sum(compact(body))},
		{"bytes", len(body)}}
	if len(cachePoints) > 0 {
		fields = append(fields, Field{"cache_points", cachePoints})
	}
	t.write(fields)
	t.last = hs
	return t.n
}

// Response records the outcome of request n. An "output" field holding a JSON
// array (json.RawMessage) is stored as the hashes of its elements.
func (t *Trace) Response(n int, ok bool, fields ...Field) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := []Field{{"n", n}, {"kind", "response"}, {"ts", t.ts()}, {"ok", ok}}
	for _, f := range fields {
		if raw, isRaw := f.Value.(json.RawMessage); f.Key == "output" && isRaw && gjson.ParseBytes(raw).IsArray() {
			hs := []string{}
			for _, it := range gjson.ParseBytes(raw).Array() {
				hs = append(hs, t.put([]byte(it.Raw)))
			}
			f.Value = hs
		}
		rec = append(rec, f)
	}
	t.write(rec)
}

// Note records something else about request n (0: none), e.g. a streamed
// reasoning summary ("summary", text).
func (t *Trace) Note(n int, kind string, fields ...Field) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var nv any
	if n > 0 {
		nv = n
	}
	t.write(append([]Field{{"n", nv}, {"kind", kind}, {"ts", t.ts()}}, fields...))
}

// Edit records a context edit: the items before it (without this turn's tail)
// and after it.
func (t *Trace) Edit(turn int, when string, old, new []json.RawMessage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	before := make([]string, len(old))
	for i, it := range old {
		before[i] = t.put(it)
	}
	after := make([]string, len(new))
	for i, it := range new {
		after[i] = t.put(it)
	}
	inBefore, inAfter := map[string]bool{}, map[string]bool{}
	for _, h := range before {
		inBefore[h] = true
	}
	for _, h := range after {
		inAfter[h] = true
	}
	removed, added := []string{}, []string{}
	for _, h := range before {
		if !inAfter[h] {
			removed = append(removed, h)
		}
	}
	for _, h := range after {
		if !inBefore[h] {
			added = append(added, h)
		}
	}
	t.write([]Field{{"kind", "edit"}, {"ts", t.ts()}, {"turn", turn}, {"when", when}, {"removed", removed},
		{"added", added}, {"after", after}})
}

// gjsonKey escapes a literal key for a gjson/sjson path.
func gjsonKey(k string) string {
	var b bytes.Buffer
	for _, c := range k {
		if bytes.ContainsRune([]byte(`.*?|#@\!=<>%:"`), c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// Record is one line of requests.jsonl.
type Record struct {
	Raw  json.RawMessage
	List []string // a request's full item list (hashes)
}

// Reader rebuilds what a session's model calls sent and received, and what its
// context edits did.
type Reader struct {
	Blobs     map[string]json.RawMessage
	Requests  map[int]Record
	Responses map[int][]json.RawMessage
	Edits     []json.RawMessage
	Notes     []json.RawMessage
}

// Read loads a trace directory.
func Read(dir string) (*Reader, error) {
	r := &Reader{Blobs: map[string]json.RawMessage{}, Requests: map[int]Record{}, Responses: map[int][]json.RawMessage{}}
	if err := eachLine(filepath.Join(dir, "blobs.jsonl"), func(line []byte) {
		g := gjson.ParseBytes(line)
		if g.Get("h").Exists() {
			r.Blobs[g.Get("h").String()] = json.RawMessage(g.Get("v").Raw)
		}
	}); err != nil {
		return nil, err
	}
	var last []string
	err := eachLine(filepath.Join(dir, "requests.jsonl"), func(line []byte) {
		if !gjson.ValidBytes(line) {
			return // a line cut by a crash mid-write
		}
		g := gjson.ParseBytes(line)
		raw := json.RawMessage(bytes.Clone(line))
		switch g.Get("kind").String() {
		case "request":
			last = advance(last, int(g.Get("keep").Int()), g.Get("add"))
			r.Requests[int(g.Get("n").Int())] = Record{Raw: raw, List: last}
		case "edit":
			r.Edits = append(r.Edits, raw)
		case "response":
			n := int(g.Get("n").Int())
			r.Responses[n] = append(r.Responses[n], raw)
		default:
			r.Notes = append(r.Notes, raw)
		}
	})
	return r, err
}

// Body is request n in compact form: its frame with the item list put back.
func (r *Reader) Body(n int) ([]byte, error) {
	rec, ok := r.Requests[n]
	if !ok {
		return nil, errors.New("calltrace: no request " + strconv.Itoa(n))
	}
	g := gjson.ParseBytes(rec.Raw)
	frame, ok := r.Blobs[g.Get("frame").String()]
	if !ok {
		return nil, errors.New("calltrace: frame missing")
	}
	var items bytes.Buffer
	items.WriteByte('[')
	for i, h := range rec.List {
		if i > 0 {
			items.WriteByte(',')
		}
		v, ok := r.Blobs[h]
		if !ok {
			return nil, errors.New("calltrace: item missing")
		}
		items.Write(v)
	}
	items.WriteByte(']')
	return sjson.SetRawBytes(bytes.Clone(frame), gjsonKey(g.Get("key").String()), items.Bytes())
}

// Check reports whether request n rebuilds to what was sent.
func (r *Reader) Check(n int) bool {
	b, err := r.Body(n)
	if err != nil {
		return false
	}
	return sum(b) == gjson.GetBytes(r.Requests[n].Raw, "sha").String()
}

// Output is the output items of the successful response to request n, or nil.
func (r *Reader) Output(n int) []json.RawMessage {
	for _, rec := range r.Responses[n] {
		g := gjson.ParseBytes(rec)
		if g.Get("ok").Bool() && g.Get("output").IsArray() {
			var out []json.RawMessage
			for _, h := range g.Get("output").Array() {
				out = append(out, r.Blobs[h.String()])
			}
			return out
		}
	}
	return nil
}
