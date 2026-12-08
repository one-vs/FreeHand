package agent

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/coder/websocket"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// The golden scenarios were recorded under this scratch root; the prompt named the
// session directory by it.
const recordedRoot = "/tmp/fhgolden"

const testPricing = `{"input": 1e-05, "cached_input": 1e-06, "output": 5e-05}`

// replay answers recorded replies in order and records the requests. JSON bodies go
// out as the recording service wrote them (compact with ", " and ": "), since an
// error body ends up verbatim in the journal.
type replay struct {
	mu       sync.Mutex
	replies  []golden.Reply
	received []golden.Recorded
}

func (r *replay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	n := len(r.received)
	r.received = append(r.received, golden.Recorded{Path: req.URL.Path, Header: req.Header.Clone(), Body: body})
	var rep *golden.Reply
	if n < len(r.replies) {
		rep = &r.replies[n]
	}
	r.mu.Unlock()
	if rep == nil {
		http.Error(w, `{"error": {"message": "script exhausted"}}`, http.StatusInternalServerError)
		return
	}
	if rep.SSE == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.Status)
		var s string
		if json.Unmarshal(rep.Body, &s) == nil {
			_, _ = io.WriteString(w, s)
		} else {
			_, _ = io.WriteString(w, mustNode(rep.Body).dump(pyOpts{ascii: true}))
		}
		return
	}
	rep.Write(w)
}

func (r *replay) requests() []golden.Recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]golden.Recorded(nil), r.received...)
}

// scenarioRun is one scenario's setup and how it is driven.
type scenarioRun struct {
	format   string
	v1       bool           // api_base ends in /v1
	config   map[string]any // added to the session config
	task     string
	drive    func(t *testing.T, a *Agent, env *testEnv)
	compact  bool // seeded history, credentials override, RunTurn
	steerWS  bool
	setupDir func(t *testing.T, env *testEnv)
}

type testEnv struct {
	tmp, session, work string
	url                string
	sc                 *golden.Scenario
	wsCreate, wsSteer  []byte
	holding            chan struct{}
}

func headless(t *testing.T, a *Agent, _ *testEnv) {
	code, err := a.Run(context.Background())
	if err != nil || code != 0 {
		t.Fatalf("run: exit %d, %v", code, err)
	}
}

var scenarios = map[string]scenarioRun{
	"simple_responses":          {format: provider.Responses, v1: true, task: "Say hello.\n", drive: headless},
	"simple_chat":               {format: provider.Chat, v1: true, task: "Say hello.\n", drive: headless},
	"simple_anthropic":          {format: provider.Anthropic, task: "Say hello.\n", drive: headless},
	"bash_responses":            {format: provider.Responses, v1: true, drive: headless},
	"bash_chat":                 {format: provider.Chat, v1: true, drive: headless},
	"bash_anthropic":            {format: provider.Anthropic, drive: headless},
	"timeout_responses":         {format: provider.Responses, v1: true, drive: headless},
	"transcript_edit_responses": {format: provider.Responses, v1: true, drive: headless},
	"api_error_last_good_responses": {format: provider.Responses, v1: true, drive: headless,
		config: map[string]any{"max_turns": 4}},
	"image_responses": {format: provider.Responses, v1: true, drive: headless,
		setupDir: func(t *testing.T, env *testEnv) {
			png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)
			if err := os.WriteFile(filepath.Join(env.work, "img.png"), png, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	"context_full_responses": {format: provider.Responses, config: map[string]any{"context_window": 272000},
		drive: func(t *testing.T, a *Agent, env *testEnv) {
			mustStart(t, a)
			status, summary, err := a.Submit(context.Background(), "hello", nil)
			want := gjson.Parse(scenarioJSON(t, env.sc, "scenario.json")).Get("result.submits.0")
			if err != nil || status != want.Get("1").String() || summary != want.Get("2").String() {
				t.Errorf("submit: %q %q %v", status, summary, err)
			}
		}},
	"interrupt_responses": {format: provider.Responses, drive: func(t *testing.T, a *Agent, env *testEnv) {
		mustStart(t, a)
		a.Observer = func(ev Event) {
			if ev.Kind == "tool_start" && gjson.GetBytes(ev.Data, "args.command").String() == "echo two" {
				a.Cancel()
			}
		}
		if _, _, err := a.Submit(context.Background(), "run two commands", nil); err == nil {
			t.Fatal("the first submit was not interrupted")
		}
		if err := a.Interrupted(); err != nil {
			t.Fatal(err)
		}
		a.Observer = nil
		status, reply, err := a.Submit(context.Background(), "never mind", nil)
		if err != nil || status != StatusReplied || reply != "ok" {
			t.Errorf("second submit: %q %q %v", status, reply, err)
		}
	}},
	"steer_responses_ws": {format: provider.Responses, steerWS: true, config: map[string]any{"mid_turn_steering": true},
		drive: func(t *testing.T, a *Agent, env *testEnv) {
			a.Steerable = true
			mustStart(t, a)
			text := gjson.GetBytes(env.wsSteer, "input").String()
			go func() {
				<-env.holding
				a.QueueMessage(text, nil)
			}()
			status, reply, err := a.Submit(context.Background(), "write a poem", nil)
			if err != nil || status != StatusReplied || reply != "Half a poem.Steered." {
				t.Errorf("submit: %q %q %v", status, reply, err)
			}
		}},
	"compaction_responses": {format: provider.Responses, compact: true},
	"compaction_chat":      {format: provider.Chat, compact: true},
	"compaction_anthropic": {format: provider.Anthropic, compact: true},
}

func mustStart(t *testing.T, a *Agent) {
	t.Helper()
	if _, err := a.Start(); err != nil {
		t.Fatal(err)
	}
}

func scenarioJSON(t *testing.T, sc *golden.Scenario, rel string) string {
	t.Helper()
	b, err := sc.ReadJSON(rel)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func compactionDrive(t *testing.T, a *Agent, env *testEnv) {
	a.Credentials = func(context.Context, bool) (provider.Credentials, error) {
		return provider.Credentials{Token: "test-key", Kind: "api_key"}, nil
	}
	mustStart(t, a)
	// The seeded history is what the compaction archived.
	matches, _ := filepath.Glob(filepath.Join(env.sc.Dir, "session", "log", "outputs", "compaction-*.json"))
	if len(matches) != 1 {
		t.Fatalf("archive: %v", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	seed, err := transcript.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	a.SetItems(seed)
	if err := a.SaveTranscript(); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveMeta(); err != nil {
		t.Fatal(err)
	}
	status, reply, err := a.RunTurn(context.Background(), true)
	if err != nil || status != StatusReplied || reply != "finished" {
		t.Errorf("run_turn: %q %q %v", status, reply, err)
	}
	if err := a.SaveMeta(); err != nil {
		t.Fatal(err)
	}
}

// fakeWS serves the recorded WebSocket frames: it reads response.create, sends the
// frames, and before response.steer.accepted signals holding and waits for the
// client's response.steer.
type fakeWS struct {
	t       *testing.T
	frames  []json.RawMessage
	holding chan struct{}
	mu      sync.Mutex
	creates [][]byte
	steers  [][]byte
}

func (f *fakeWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		f.t.Errorf("accept: %v", err)
		return
	}
	c.SetReadLimit(-1)
	defer c.CloseNow()
	ctx := r.Context()
	_, data, err := c.Read(ctx)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.creates = append(f.creates, data)
	f.mu.Unlock()
	for _, fr := range f.frames {
		if gjson.GetBytes(fr, "type").String() == "response.steer.accepted" {
			close(f.holding)
			_, s, err := c.Read(ctx)
			if err != nil {
				f.t.Errorf("no steer: %v", err)
				return
			}
			f.mu.Lock()
			f.steers = append(f.steers, s)
			f.mu.Unlock()
		}
		var b bytes.Buffer
		_ = json.Compact(&b, fr)
		if c.Write(ctx, websocket.MessageText, b.Bytes()) != nil {
			return
		}
	}
	_, _, _ = c.Read(ctx)
}

var winPath = regexp.MustCompile(`<(SESSION|WORK|TMP)>\\[^"\s]*`)

// normalizer applies the recording's masks for both the real directories and the
// recorded ones the prompt names.
type normalizer struct {
	real, recorded golden.Masks
}

func (n normalizer) str(s string) string {
	s = n.recorded.String(n.real.String(s))
	if filepath.Separator == '\\' {
		s = winPath.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, `\`, "/") })
	}
	return s
}

func (n normalizer) json(t *testing.T, raw []byte) []byte {
	t.Helper()
	v, err := n.real.Normalize(raw)
	if err != nil {
		t.Fatalf("normalize: %v\n%s", err, raw)
	}
	v, err = n.recorded.Normalize(v)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Separator == '\\' {
		v = []byte(winPath.ReplaceAllStringFunc(string(v), func(m string) string {
			return strings.ReplaceAll(m, `\\`, "/")
		}))
	}
	return v
}

func setGoldenEnv(t *testing.T, tmp string) {
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("FH_ANTHROPIC_KEY", "sk-ant-test")
}

func readPrompt(t *testing.T) []byte {
	t.Helper()
	root, err := golden.Root()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(root)), "internal", "assets", "prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// runScenario sets up and drives one recorded scenario; it returns the agent, the
// environment and the replay server (nil for WebSocket).
func runScenario(t *testing.T, name string) (*Agent, *testEnv, *replay, *fakeWS) {
	t.Helper()
	run, ok := scenarios[name]
	if !ok {
		t.Fatalf("no setup for scenario %s", name)
	}
	root, err := golden.Root()
	if err != nil {
		t.Fatal(err)
	}
	sc, err := golden.Load(root, name)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	env := &testEnv{tmp: tmp, session: filepath.Join(tmp, "session"), work: filepath.Join(tmp, "work"), sc: sc}
	for _, d := range []string{env.session, env.work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var rp *replay
	var ws *fakeWS
	var srv *httptest.Server
	if run.steerWS {
		var frames []json.RawMessage
		if err := json.Unmarshal([]byte(scenarioJSON(t, sc, "responses/ws_frames.json")), &frames); err != nil {
			t.Fatal(err)
		}
		env.wsCreate = []byte(scenarioJSON(t, sc, "requests/001.ws_create.json"))
		env.wsSteer = []byte(scenarioJSON(t, sc, "requests/001.ws_steer.json"))
		env.holding = make(chan struct{})
		ws = &fakeWS{t: t, frames: frames, holding: env.holding}
		srv = httptest.NewServer(ws)
	} else {
		rp = &replay{}
		for _, ex := range sc.Exchanges {
			rp.replies = append(rp.replies, ex.Reply)
		}
		srv = httptest.NewServer(rp)
	}
	t.Cleanup(srv.Close)
	env.url = srv.URL

	cfg := map[string]any{"api_base": srv.URL, "model": "fake", "workdir": env.work, "bash_timeout_s": 20,
		"api_key_env": nil, "pricing_per_token": json.RawMessage(testPricing)}
	if run.v1 {
		cfg["api_base"] = srv.URL + "/v1"
	}
	switch {
	case run.compact:
		cfg["provider"] = run.format
		cfg["reasoning_effort"] = "low"
		cfg["compaction"] = map[string]any{"enabled": true, "threshold_tokens": 2000, "keep_recent_tokens": 200}
	case run.format == provider.Chat:
		cfg["provider"], cfg["model"], cfg["pricing_per_token"] = provider.Chat, "some/model", nil
	case run.format == provider.Anthropic:
		cfg["provider"], cfg["api_key_env"] = provider.Anthropic, "FH_ANTHROPIC_KEY"
		cfg["model"], cfg["pricing_per_token"] = "claude-opus-5-5", nil
	}
	for k, v := range run.config {
		cfg[k] = v
	}
	rawCfg, _ := json.Marshal(cfg)
	write := func(rel string, data []byte) {
		if err := os.WriteFile(filepath.Join(env.session, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config.json", rawCfg)
	write("prompt.md", readPrompt(t))
	task := run.task
	if task == "" {
		task = "Create hello.txt containing hello.\n"
	}
	write("task.md", []byte(task))
	if run.setupDir != nil {
		run.setupDir(t, env)
	}

	a, err := New(env.session)
	if err != nil {
		t.Fatal(err)
	}
	a.User = "golden"
	a.PromptSessionDir = recordedRoot + "/" + name + "/session"
	drive := run.drive
	if run.compact {
		drive = compactionDrive
	}
	drive(t, a, env)
	return a, env, rp, ws
}

func (env *testEnv) normalizer(name string) normalizer {
	return normalizer{
		real:     golden.Masks{Session: env.session, Work: env.work, Tmp: env.tmp},
		recorded: golden.Masks{Session: recordedRoot + "/" + name + "/session", Work: recordedRoot + "/" + name + "/work"},
	}
}

func TestGolden(t *testing.T) {
	root, err := golden.Root()
	if err != nil {
		t.Fatal(err)
	}
	names, err := golden.Scenarios(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != len(scenarios) {
		t.Errorf("%d recorded scenarios, %d set up", len(names), len(scenarios))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			_, env, rp, ws := runScenario(t, name)
			n := env.normalizer(name)
			compareSession(t, env, n)
			if rp != nil {
				compareRequests(t, env, n, rp.requests())
			}
			if ws != nil {
				ws.mu.Lock()
				creates := ws.creates
				ws.mu.Unlock()
				if len(creates) != 1 {
					t.Fatalf("%d response.create messages", len(creates))
				}
				if eq, d := golden.EqualOrdered(n.json(t, creates[0]), env.wsCreate); !eq {
					t.Errorf("response.create: %s", d)
				}
			}
		})
	}
}

func compareRequests(t *testing.T, env *testEnv, n normalizer, got []golden.Recorded) {
	t.Helper()
	if len(got) != len(env.sc.Exchanges) {
		t.Errorf("%d requests, recorded %d", len(got), len(env.sc.Exchanges))
	}
	for i := 0; i < min(len(got), len(env.sc.Exchanges)); i++ {
		ex := env.sc.Exchanges[i]
		if eq, d := golden.EqualOrdered(n.json(t, got[i].Body), ex.Body); !eq {
			t.Errorf("request %d: %s", ex.N, d)
		}
		if p, _, _ := strings.Cut(ex.Path, "?"); got[i].Path != p {
			t.Errorf("request %d path %q, recorded %q", ex.N, got[i].Path, ex.Path)
		}
	}
}

func compareJSONFile(t *testing.T, n normalizer, gotPath, wantPath string) {
	t.Helper()
	want, werr := os.ReadFile(wantPath)
	got, gerr := os.ReadFile(gotPath)
	if os.IsNotExist(werr) {
		if gerr == nil {
			t.Errorf("%s exists, not recorded", filepath.Base(gotPath))
		}
		return
	}
	if werr != nil || gerr != nil {
		t.Errorf("%s: %v / %v", filepath.Base(wantPath), werr, gerr)
		return
	}
	if eq, d := golden.EqualOrdered(n.json(t, got), want); !eq {
		t.Errorf("%s: %s\n got: %s", filepath.Base(wantPath), d, golden.Pretty(n.json(t, got)))
	}
}

func compareSession(t *testing.T, env *testEnv, n normalizer) {
	t.Helper()
	want := filepath.Join(env.sc.Dir, "session")
	compareJSONFile(t, n, filepath.Join(env.session, "transcript.json"), filepath.Join(want, "transcript.json"))
	compareJSONFile(t, n, filepath.Join(env.session, ".state", "transcript.last_good.json"),
		filepath.Join(want, ".state", "transcript.last_good.json"))
	compareJSONFile(t, n, filepath.Join(env.session, ".state", "meta.json"), filepath.Join(want, ".state", "meta.json"))
	compareJournal(t, n, filepath.Join(env.session, "log", "journal.jsonl"), filepath.Join(want, "log", "journal.jsonl"))
	compareText(t, n, filepath.Join(env.session, "log", "result.md"), filepath.Join(want, "log", "result.md"))
	compareOutputs(t, n, filepath.Join(env.session, "log", "outputs"), filepath.Join(want, "log", "outputs"))
}

func compareJournal(t *testing.T, n normalizer, gotPath, wantPath string) {
	t.Helper()
	got, err := os.ReadFile(gotPath)
	if err != nil {
		t.Errorf("journal: %v", err)
		return
	}
	want, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	gl := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	wl := strings.Split(strings.TrimSuffix(string(want), "\n"), "\n")
	for i := 0; i < max(len(gl), len(wl)); i++ {
		switch {
		case i >= len(gl):
			t.Errorf("journal line %d missing: %s", i+1, wl[i])
			continue
		case i >= len(wl):
			t.Errorf("journal line %d not recorded: %s", i+1, n.str(gl[i]))
			continue
		}
		// Each line is written in the session-file JSON form.
		if re := mustNode([]byte(gl[i])).dump(pyOpts{}); re != gl[i] {
			t.Errorf("journal line %d is not in the session-file form:\n%s\n%s", i+1, gl[i], re)
		}
		if eq, d := golden.EqualOrdered(n.json(t, []byte(gl[i])), []byte(wl[i])); !eq {
			t.Errorf("journal line %d: %s\n got:  %s\n want: %s", i+1, d, n.json(t, []byte(gl[i])), wl[i])
		}
	}
}

func compareText(t *testing.T, n normalizer, gotPath, wantPath string) {
	t.Helper()
	want, werr := os.ReadFile(wantPath)
	got, gerr := os.ReadFile(gotPath)
	if os.IsNotExist(werr) {
		if gerr == nil {
			t.Errorf("%s exists, not recorded", filepath.Base(gotPath))
		}
		return
	}
	if gerr != nil {
		t.Errorf("%s: %v", filepath.Base(gotPath), gerr)
		return
	}
	if g := n.str(string(got)); g != string(want) {
		t.Errorf("%s:\n got: %q\nwant: %q", filepath.Base(wantPath), g, want)
	}
}

func compareOutputs(t *testing.T, n normalizer, gotDir, wantDir string) {
	t.Helper()
	list := func(dir string, mask bool) map[string]string {
		out := map[string]string{}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			name := e.Name()
			if mask {
				name = n.str(name)
			} else {
				name = unmapName(name)
			}
			out[name] = filepath.Join(dir, e.Name())
		}
		return out
	}
	got, want := list(gotDir, true), list(wantDir, false)
	var names []string
	for k := range want {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		g, ok := got[k]
		if !ok {
			t.Errorf("outputs/%s missing", k)
			continue
		}
		if strings.HasSuffix(k, ".json") {
			compareJSONFile(t, n, g, want[k])
		} else {
			compareText(t, n, g, want[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("outputs/%s not recorded", k)
		}
	}
}

// ---- A4: the model's edit of transcript.json reaches the next request -------------------------------------------- //

func TestTranscriptEditMidTurn(t *testing.T) {
	_, env, rp, _ := runScenario(t, "transcript_edit_responses")
	reqs := rp.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	first := gjson.GetBytes(reqs[1].Body, "input.0.content.0.text").String()
	if first != "Create hello.txt containing hello. (edited by the model)\n" {
		t.Errorf("request 2 starts with %q", first)
	}
	// The turn's own items follow the edited ones, then the notes.
	input := gjson.GetBytes(reqs[1].Body, "input").Array()
	kinds := []string{}
	for _, it := range input {
		kinds = append(kinds, it.Get("type").String()+"/"+it.Get("role").String())
	}
	want := "message/user reasoning/ function_call/ function_call_output/ message/developer message/developer"
	if strings.Join(kinds, " ") != want {
		t.Errorf("request 2 items: %s", strings.Join(kinds, " "))
	}
	if !strings.Contains(input[4].Get("content.0.text").String(), "loaded your edited transcript.json (1 -> 1 items") {
		t.Errorf("no edit note: %s", input[4].Raw)
	}
	_ = env
}

func TestTranscriptEditBetweenTurns(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	rp := &replay{replies: []golden.Reply{sseText("first"), sseText("second")}}
	srv := httptest.NewServer(rp)
	defer srv.Close()
	session := filepath.Join(tmp, "s")
	if err := os.MkdirAll(session, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"api_base": %q, "model": "fake", "workdir": %q, "api_key_env": null}`, srv.URL, tmp)
	if err := os.WriteFile(filepath.Join(session, "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := New(session)
	if err != nil {
		t.Fatal(err)
	}
	mustStart(t, a)
	if _, _, err := a.Submit(context.Background(), "one", nil); err != nil {
		t.Fatal(err)
	}
	// The person (or the model, between turns) drops everything but the first message.
	items, _, err := transcript.Load(filepath.Join(session, "transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	edited := transcript.Items{json.RawMessage(strings.Replace(string(items[0]), `"one"`, `"one (edited)"`, 1))}
	raw, _ := json.Marshal(map[string]any{"items": edited})
	if err := os.WriteFile(filepath.Join(session, "transcript.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Submit(context.Background(), "two", nil); err != nil {
		t.Fatal(err)
	}
	reqs := rp.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	input := gjson.GetBytes(reqs[1].Body, "input").Array()
	if len(input) != 3 || input[0].Get("content.0.text").String() != "one (edited)" ||
		!strings.Contains(input[1].Get("content.0.text").String(), "loaded your edited transcript.json (3 -> 1 items)") ||
		input[2].Get("content.0.text").String() != "two" {
		t.Errorf("request 2 input: %s", gjson.GetBytes(reqs[1].Body, "input").Raw)
	}
	journal, _ := os.ReadFile(filepath.Join(session, "log", "journal.jsonl"))
	if !strings.Contains(string(journal), `"kind": "transcript_edit", "when": "between turns", "items_before": 3, "items_after": 1`) {
		t.Errorf("journal:\n%s", journal)
	}
}

// sseText is a Responses SSE reply with one assistant message.
func sseText(text string) golden.Reply {
	ev := func(kind, data string) golden.SSEEvent {
		k := kind
		return golden.SSEEvent{Event: &k, Data: json.RawMessage(data)}
	}
	msg := fmt.Sprintf(`{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": %q, "annotations": []}]}`, text)
	return golden.Reply{Status: 200, ContentType: "text/event-stream", SSE: []golden.SSEEvent{
		ev("response.output_item.done", `{"type": "response.output_item.done", "output_index": 0, "item": `+msg+`}`),
		ev("response.completed", `{"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": "fake", "output": [], "usage": {"input_tokens": 10, "output_tokens": 2}}}`),
	}}
}

// unmapName undoes the checkout's mapping of characters Windows forbids in file
// names (<RAND8> is stored with them shifted into U+F000..U+F07F).
func unmapName(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0xF000 && r < 0xF080 {
			return r - 0xF000
		}
		return r
	}, name)
}
