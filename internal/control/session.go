package control

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/snapshots"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/tidwall/gjson"
)

// ImagesMax is how many images one message may carry.
const ImagesMax = 8

// Error is something the person has to know before a command can be done; the
// message is for them, Detail for a bug report.
type Error struct {
	Msg    string
	Detail string
}

func (e *Error) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

// ErrClosed is returned by a command sent to a closed session.
var ErrClosed = errors.New("the session is closed")

// Image is an image sent with a message.
type Image struct {
	Name string
	Data []byte
}

// waiting is a message sent while the model works.
type waiting struct {
	ID     string           `json:"id"`
	Text   string           `json:"text"`
	Mode   string           `json:"mode"`
	Images []map[string]any `json:"images"`
	data   []Image
}

// snapshot is what the state shows of the agent, read by its owner.
type snapshot struct {
	doc     *config.Doc // a copy: read only
	cfg     gjson.Result
	meta    gjson.Result
	items   int
	undoOff string
}

// Session runs one session. Its actor goroutine owns the agent: between turns
// it alone touches it, and while a turn runs it hands the agent to the turn's
// goroutine until the turn reports back. HTTP handlers only send commands and
// read the state snapshot.
type Session struct {
	Dir    string
	Cwd    string
	Events *EventLog

	inbox chan func()
	quit  chan struct{}
	done  chan struct{}
	turns sync.WaitGroup
	close sync.Once

	// owned by the actor (or the turn goroutine while a turn runs)
	ag        *agent.Agent
	snaps     *snapshots.Snapshots
	fresh     bool
	deferred  []waiting
	cancel    context.CancelFunc
	said      strings.Builder
	saidAt    int
	turnTools int
	tail      *tailer
	journal   int64 // how much of the journal this process has accounted for

	// shared, under mu
	mu             sync.Mutex
	busy           bool
	stopping       bool
	queued         []string
	waiting        []waiting
	retry          Event
	doing          Event
	transport      Event
	askedAt        float64
	elsewhere      bool // another process runs a turn of this session
	elsewhereSince any
	suggestionTurn any
	pending        map[string]any
	shellCancel    context.CancelFunc
	mcp            []string
	snap           snapshot
	// bg counts the background work a session starts besides its turns (titles).
	bg      sync.WaitGroup
	titling bool
	sugg    *suggestions
	opts    Options
	// active is when something last happened here (an event, a shell command).
	active time.Time
	// users follows the person's messages in the journal.
	users *session.UserLog
}

// Open starts the session in directory dir, working in cwd.
func Open(dir, cwd string) (*Session, error) { return OpenWith(dir, cwd, Options{}) }

// OpenWith is Open within the bounds o.
func OpenWith(dir, cwd string, o Options) (*Session, error) {
	ag, err := agent.New(dir)
	if err != nil {
		return nil, err
	}
	s := &Session{Dir: dir, Cwd: cwd, Events: NewEventLog(), inbox: make(chan func()),
		quit: make(chan struct{}), done: make(chan struct{}), ag: ag, pending: map[string]any{}, opts: o,
		active: time.Now(), users: session.NewUserLog(dir)}
	s.Events.seq = o.Seq
	ag.Steerable = true
	ag.LoginHint = "Settings"
	ag.Observer = s.observe
	resumed, err := ag.Start()
	if err != nil {
		return nil, err
	}
	if err := ag.StartExecutor(context.Background()); err != nil {
		return nil, err
	}
	s.fresh = !resumed || len(ag.Items()) == 0
	workdir := ag.Config().String("workdir")
	if workdir == "" {
		workdir = cwd
	}
	s.snaps = snapshots.New(dir, workdir)
	s.suggestionTurn = readSuggestionTurn(dir)
	s.sugg = newSuggestions(filepath.Join(dir, ".state", "suggestion.json"), s.publishSuggestion)
	s.attachHooks(workdir)
	s.Events.onEmit = s.track
	s.refresh()
	s.elsewhere = s.lockedElsewhere()
	s.journal = journalSize(dir)
	go s.run()
	go s.watch()
	return s, nil
}

func readSuggestionTurn(dir string) any {
	raw, err := os.ReadFile(filepath.Join(dir, ".state", "workbench.json"))
	if err != nil {
		return nil
	}
	m := gjson.ParseBytes(raw)
	if o := m.Get("outcome").String(); o == "replied" || o == "done" {
		if t := m.Get("turn_id"); t.Type == gjson.String {
			return t.String()
		}
	}
	return nil
}

// run is the actor.
func (s *Session) run() {
	defer close(s.done)
	for {
		select {
		case f := <-s.inbox:
			if err := safely("the session", f); err != nil {
				s.recovered(err)
			}
		case <-s.quit:
			if s.cancel != nil {
				s.cancel()
			}
			s.ag.Cancel()
			s.turns.Wait()
			s.sugg.close()
			s.bg.Wait()
			_ = s.ag.Close()
			s.Events.CloseAll()
			return
		}
	}
}

// do runs f on the actor and waits for it.
func (s *Session) do(f func()) error {
	ran := make(chan error, 1)
	select {
	case s.inbox <- func() { ran <- safely("a command", f) }:
	case <-s.done:
		return ErrClosed
	}
	select {
	case err := <-ran:
		return err
	case <-s.done:
		return ErrClosed
	}
}

// post hands f to the actor from a turn goroutine; it is dropped once the
// session is closing.
func (s *Session) post(f func()) {
	select {
	case s.inbox <- f:
	case <-s.quit:
	}
}

// Close stops a running turn, waits for it and ends the actor and every event
// stream.
func (s *Session) Close() {
	s.close.Do(func() { close(s.quit) })
	<-s.done
}

// Busy reports whether a turn runs.
func (s *Session) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy
}

// IdleFor is how long nothing has happened in the session as of now: 0 while
// a turn runs (here or in another process), a shell command runs, messages
// wait or an event stream is open.
func (s *Session) IdleFor(now time.Time) time.Duration {
	if s.Events.Subscribers() > 0 { // the log's lock is taken before s.mu (see track)
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy || s.shellCancel != nil || len(s.waiting) > 0 || s.elsewhere || now.Before(s.active) {
		return 0
	}
	return now.Sub(s.active)
}

// AskedAt is when the person last sent a message that started a turn (0 if
// never in this process).
func (s *Session) AskedAt() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.askedAt
}

// refresh copies what the state shows of the agent; only the agent's owner
// calls it.
func (s *Session) refresh() {
	doc := s.ag.Config().Clone()
	snap := snapshot{doc: doc, cfg: gjson.ParseBytes(doc.Bytes()), meta: gjson.ParseBytes(s.ag.Meta()),
		items: len(s.ag.Items()), undoOff: s.snaps.Disabled}
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
}

// Emit adds an event to the session's log.
func (s *Session) Emit(ev Event) Event { return s.Events.Emit(ev) }

// track keeps what events say about the turn; it runs under the log's lock.
func (s *Session) track(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = time.Now()
	kind := ev.Type()
	switch kind {
	case "retry":
		s.retry = copyEvent(ev)
	case "model_call", "text", "reasoning", "tool_start", "retry_end", "turn_end", "transport_fallback":
		s.retry = nil
	}
	s.doing = doing(ev, s.doing)
	switch kind {
	case "transport_fallback":
		s.transport = copyEvent(ev)
	case "model_call", "turn_end":
		s.transport = nil
	}
}

func copyEvent(ev Event) Event {
	out := make(Event, len(ev))
	for k, v := range ev {
		out[k] = v
	}
	return out
}

// doing is what a turn is at after ev: thinking, writing, running a command or
// another tool, retrying, compacting; nil once it ended.
func doing(ev Event, was Event) Event {
	label := Event{}
	if was != nil {
		if l, _ := was["label"].(string); l != "" {
			label["label"] = l
		}
	}
	with := func(e Event) Event {
		for k, v := range label {
			e[k] = v
		}
		return e
	}
	wasKind := ""
	if was != nil {
		wasKind, _ = was["kind"].(string)
	}
	switch ev.Type() {
	case "model_call", "reasoning", "tool_end", "retry_end":
		if ev.Type() == "reasoning" && wasKind == "thinking" {
			return was
		}
		return with(Event{"kind": "thinking"})
	case "text":
		if wasKind == "writing" {
			return was
		}
		return with(Event{"kind": "writing"})
	case "tool_start":
		args, _ := ev["args"].(map[string]any)
		description, _ := args["description"].(string)
		description = clipRunes(strings.Join(strings.Fields(description), " "), 120)
		line := description
		if line == "" {
			command, _ := args["command"].(string)
			for _, ln := range strings.Split(command, "\n") {
				if t := strings.TrimSpace(ln); t != "" {
					line = t
					break
				}
			}
		}
		if description != "" {
			label = Event{"label": description}
		}
		if name, _ := ev["name"].(string); name == "bash" {
			return with(Event{"kind": "command", "text": clipRunes(line, 160)})
		}
		name, _ := ev["name"].(string)
		return with(Event{"kind": "tool", "text": name})
	case "retry":
		return with(Event{"kind": "retrying"})
	case "compaction_start":
		return with(Event{"kind": "compacting"})
	case "turn_end", "idle", "interrupt":
		return nil
	}
	return was
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// State is what an interface shows around the conversation.
func (s *Session) State() Event {
	info, _ := session.ReadInfo(s.Dir)
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, m := s.snap.cfg, s.snap.meta
	var project any
	if info.Project != "" {
		project = info.Project
	}
	var since any
	if s.busy {
		since = s.askedAt
	} else if s.elsewhere {
		since = s.elsewhereSince
	}
	waitingOut := make([]waiting, len(s.waiting))
	copy(waitingOut, s.waiting)
	pending := make(map[string]any, len(s.pending))
	for k, v := range s.pending {
		pending[k] = v
	}
	model := cfg.Get("model").String()
	if p, ok := s.pending["model"].(string); ok && p != "" {
		model = p
	}
	efforts := session.ModelEfforts(s.snap.doc, model)
	if efforts == nil {
		efforts = []string{}
	}
	provider := cfg.Get("provider").String()
	if provider == "" {
		provider = config.ProviderResponses
	}
	connection := cfg.Get("connection_id").String()
	if connection == "" {
		connection = "current"
	}
	var contextShare any
	if w := cfg.Get("context_window").Float(); w > 0 {
		contextShare = m.Get("last_context_tokens").Float() / w
	}
	return Event{
		"id": filepath.Base(s.Dir), "title": info.Title, "cwd": s.Cwd, "busy": s.busy, "project": project,
		"stopping": s.stopping, "retry": nilEvent(s.retry), "transport_notice": nilEvent(s.transport),
		"elsewhere": s.elsewhere && !s.busy, "pinned": info.Raw.Get("pinned").Bool(), "archived": info.Raw.Get("archived").Bool(),
		"model": value(cfg.Get("model")), "reasoning_effort": value(cfg.Get("reasoning_effort")),
		"efforts": efforts, "compaction": value(cfg.Get("compaction")),
		"progress_updates": cfg.Get("progress_updates").Type == gjson.True,
		"next_question":    cfg.Get("next_question").Type == gjson.True, "suggestion_turn": s.suggestionTurn,
		"provider": provider, "models_scope": ModelsScope(s.snap.doc), "connection": connection,
		"account": AccountText(s.snap.doc, m), "service": ServiceText(s.snap.doc, m.Get("auth").String()), "context_tokens": m.Get("last_context_tokens").Int(), "context_window": value(cfg.Get("context_window")),
		"context_share": contextShare, "cost": CostText(m, false), "model_calls": m.Get("model_calls").Int(), "since": since,
		"steer": false, "commands": m.Get("bash_calls").Int(), "items": s.snap.items,
		"undo_off": nilString(s.snap.undoOff), "queued": append([]string{}, s.queued...),
		"queued_messages": waitingOut, "pending": pending,
	}
}

func nilEvent(e Event) any {
	if e == nil {
		return nil
	}
	return copyEvent(e)
}

func nilString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// value is a JSON value as a Go value (nil when missing).
func value(r gjson.Result) any {
	if !r.Exists() {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(r.Raw), &v) != nil {
		return nil
	}
	return v
}

// ---- commands -------------------------------------------------------------------------------------------------- //

// Send starts a turn, or while one runs either steers it ("steer": the message
// reaches the model at its next step) or queues a separate turn after it
// ("queue"). It returns "started" or "queued".
func (s *Session) Send(text string, images []Image, mode string) (string, error) {
	if mode != "steer" && mode != "queue" {
		return "", refuse("Message mode must be steer or queue.")
	}
	text = strings.TrimSpace(text)
	if text == "" && len(images) == 0 {
		return "", refuse("The message is empty.")
	}
	if text == "" {
		text = "(see the image)"
	}
	if len(images) > ImagesMax {
		images = images[:ImagesMax]
	}
	var result string
	var err error
	if derr := s.do(func() { result, err = s.send(text, images, mode) }); derr != nil {
		return "", derr
	}
	return result, err
}

func (s *Session) send(text string, images []Image, mode string) (string, error) {
	s.mu.Lock()
	busy := s.busy
	s.mu.Unlock()
	if busy {
		s.mu.Lock()
		full := s.opts.Queue > 0 && len(s.waiting) >= s.opts.Queue
		s.mu.Unlock()
		if full {
			return "", refuse("%d messages already wait for the model; send this one once it is done.", s.opts.Queue)
		}
		w := waiting{ID: randomID(), Text: text, Mode: mode, Images: []map[string]any{}, data: images}
		for _, img := range images {
			name, err := storeImage(filepath.Join(s.Dir, ".state", "queue"), img.Data)
			if err != nil {
				return "", err
			}
			w.Images = append(w.Images, map[string]any{"name": img.Name, "picture": name})
		}
		s.mu.Lock()
		s.queued = append(s.queued, text)
		s.waiting = append(s.waiting, w)
		s.mu.Unlock()
		if mode == "queue" {
			s.deferred = append(s.deferred, w)
		} else {
			s.ag.QueueMessage(text, imageParts(images))
		}
		s.Emit(Event{"type": "queue_changed", "state": s.State()})
		return "queued", nil
	}
	if s.lockedElsewhere() {
		s.mu.Lock()
		s.elsewhere = true
		s.mu.Unlock()
		return "", refuse("The model is working on this session in another Freehand window or terminal. " +
			"Your message stays in the input: send it once that turn is done.")
	}
	if problem := session.CredentialsProblem(s.ag.Config()); problem != "" {
		return "", &Error{Msg: problem}
	}
	held := false
	if g := s.opts.Gate; g != nil && g.refuse {
		if !g.try() {
			return "", refuse("%d turns already run at once; send this again when one of them is done.", g.Size())
		}
		held = true
	}
	s.mu.Lock()
	s.busy, s.stopping = true, false
	s.askedAt = session.Now()
	s.mu.Unlock()
	s.Emit(Event{"type": "user", "text": text, "images": len(images), "n": len(s.asked())})
	s.startTurn(text, images, held)
	return "started", nil
}

// Interrupt stops the running turn (the person pressed Stop).
func (s *Session) Interrupt() error {
	s.mu.Lock()
	if s.shellCancel != nil {
		s.shellCancel()
	}
	s.mu.Unlock()
	return s.do(func() {
		s.mu.Lock()
		if !s.busy {
			s.mu.Unlock()
			return
		}
		first := !s.stopping
		s.stopping = true
		s.mu.Unlock()
		if first {
			s.Emit(Event{"type": "stopping"})
		}
		if s.cancel != nil {
			s.cancel()
		}
		s.ag.Cancel()
	})
}

// Unqueue takes back a message sent while the model works, by its ID (or its
// text when id is empty), while the model has not read it.
func (s *Session) Unqueue(text, id string) error {
	var err error
	if derr := s.do(func() { err = s.unqueue(text, id) }); derr != nil {
		return derr
	}
	return err
}

func (s *Session) unqueue(text, id string) error {
	s.mu.Lock()
	idx := -1
	for i, w := range s.waiting {
		if (id != "" && w.ID == id) || (id == "" && w.Text == text) {
			idx = i
			if id != "" {
				break
			}
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return refuse("The model has read it already.")
	}
	w := s.waiting[idx]
	s.mu.Unlock()
	if w.Mode == "steer" && !s.ag.Unqueue(w.Text) {
		return refuse("The model has read it already.")
	}
	if w.Mode == "queue" {
		for i, d := range s.deferred {
			if d.ID == w.ID {
				s.deferred = append(s.deferred[:i:i], s.deferred[i+1:]...)
				break
			}
		}
	}
	s.mu.Lock()
	s.forgetLocked(w.ID)
	s.mu.Unlock()
	s.Emit(Event{"type": "unqueued", "text": w.Text, "queue_id": w.ID, "state": s.State()})
	return nil
}

// forgetLocked drops the waiting message id and one queued copy of its text.
func (s *Session) forgetLocked(id string) *waiting {
	for i, w := range s.waiting {
		if w.ID == id {
			s.waiting = append(s.waiting[:i:i], s.waiting[i+1:]...)
			for j, q := range s.queued {
				if q == w.Text {
					s.queued = append(s.queued[:j:j], s.queued[j+1:]...)
					break
				}
			}
			return &w
		}
	}
	return nil
}

// forgetText drops the first waiting message of mode with this text.
func (s *Session) forgetText(text, mode string) *waiting {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.waiting {
		if w.Text == text && w.Mode == mode {
			return s.forgetLocked(w.ID)
		}
	}
	return nil
}

// Edit runs fn on the actor with the agent while no turn runs (a change of the
// session's settings or files); while one runs it is refused.
func (s *Session) Edit(fn func(a *agent.Agent) error) error {
	var err error
	if derr := s.do(func() {
		if s.Busy() {
			err = refuse("This waits until the model is done.")
			return
		}
		err = fn(s.ag)
		s.refresh()
	}); derr != nil {
		return derr
	}
	return err
}

// ---- turns ----------------------------------------------------------------------------------------------------- //

// turnResult is what a turn goroutine reports back to the actor.
type turnResult struct {
	ok          bool
	interrupted Event
	// end is the turn's turn_end, sent by the actor right before idle so that
	// nothing reads the turn as over while the session is still busy.
	end Event
}

// startTurn hands the agent to a new turn goroutine; the actor calls it. held
// reports that the turn already has its place at the gate.
func (s *Session) startTurn(text string, images []Image, held bool) {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.turns.Add(1)
	go func() {
		defer s.turns.Done()
		var res turnResult
		if g := s.opts.Gate; g != nil {
			if !held {
				if !g.try() {
					s.Emit(Event{"type": "turn_wait", "running": g.Running()})
					if g.acquire(ctx) != nil {
						cancel()
						s.post(func() {
							s.afterTurn(turnResult{interrupted: Event{"type": "turn_end", "status": "interrupted", "summary": "", "kept": false}})
						})
						return
					}
				}
			}
			defer g.release()
		}
		if err := safely("the turn", func() { res = s.turn(ctx, text, images) }); err != nil {
			res = turnResult{end: Event{"type": "turn_end", "status": "error", "summary": err.Error()}}
		}
		cancel()
		s.post(func() { s.afterTurn(res) })
	}()
}

// turn runs one turn on the turn goroutine.
func (s *Session) turn(ctx context.Context, text string, images []Image) turnResult {
	s.ag.Sync()
	at := len(s.ag.Items())
	asked := text
	sent := session.Now()
	s.turnTools = 0
	label := strings.TrimSpace(text)
	if i := strings.IndexByte(label, '\n'); i >= 0 {
		label = label[:i]
	}
	var commit *string
	if c := s.snaps.Checkpoint(clipRunes(label, 80)); c != "" {
		commit = &c
	}
	records := session.Messages(s.Dir)
	journaled := len(s.asked())
	_ = session.SaveMessages(s.Dir, append(records, session.Message{Items: at, Commit: commit,
		Text: clipRunes(asked, 4000), Time: sent}))
	for _, img := range images {
		_, _ = storeImage(s.Dir, img.Data)
	}
	if s.fresh {
		trusted := s.ag.Config().Get("project_instructions").Type != gjson.False
		text = session.ContextBlock(s.Cwd, 0, trusted, s.mcpNames()) + text
		s.fresh = false
	}
	t0 := time.Now()
	status, summary, err := s.ag.Submit(ctx, text, imageParts(images))
	if err != nil && len(s.asked()) == journaled {
		// stopped before the message reached the journal: its record goes too,
		// so records and messages stay in step
		_ = session.SaveMessages(s.Dir, records)
	}
	if s.tail != nil { // a command cut off by the stop
		s.tail.stop()
		s.tail = nil
	}
	commitID := ""
	if commit != nil {
		commitID = *commit
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return turnResult{interrupted: s.interrupted(commitID)}
	case errors.Is(err, agent.ErrSessionBusy):
		s.mu.Lock()
		s.elsewhere = true
		s.mu.Unlock()
		return turnResult{end: Event{"type": "turn_end", "status": "error", "not_sent": []string{asked},
			"give_back": []string{asked}, "summary": "The model is working on this session in another Freehand " +
				"window or terminal; your message was not sent."}}
	case err != nil:
		s.reportChanges(commitID)
		return turnResult{end: Event{"type": "turn_end", "status": "error", "summary": err.Error()}}
	}
	s.reportChanges(commitID)
	shown := summary
	if status == agent.StatusReplied {
		shown = ""
	}
	elapsed := float64(time.Since(t0).Milliseconds()/100) / 10
	s.markOutcome(status, summary)
	s.refresh()
	end := Event{"type": "turn_end", "status": status, "summary": shown, "elapsed_s": elapsed}
	runHookEvent("post_turn", []tool.Field{{Key: "session", Value: filepath.Base(s.Dir)}, {Key: "cwd", Value: s.Cwd},
		{Key: "status", Value: status}, {Key: "elapsed_s", Value: elapsed}}, s.Cwd, false)
	ok := status == agent.StatusReplied || status == agent.StatusDone
	s.mu.Lock()
	title := ok && !s.titling && AutoTitles()
	if title {
		s.titling = true // one try per opening: a failed one is not repeated
		s.bg.Add(1)
	}
	s.mu.Unlock()
	if title {
		go s.name()
	}
	return turnResult{ok: ok, end: end}
}

// interrupted closes a stopped turn: what the person read of a reply stays in
// the conversation, and messages that did not reach the model go back.
func (s *Session) interrupted(commit string) Event {
	cut := strings.TrimSpace(s.said.String())
	var kept json.RawMessage
	if cut != "" && len(s.ag.Items()) == s.saidAt {
		kept = saidItem(s.ag.Format(), cut)
		if kept != nil {
			appendJournal(s.Dir, s.ag.Turn(), "assistant", "text", cut)
		}
	}
	_ = s.ag.Interrupted()
	if kept != nil {
		s.ag.SetItems(append(s.ag.Items(), kept))
		_ = s.ag.SaveTranscript()
		_ = s.ag.SaveMeta()
	}
	s.said.Reset()
	if s.turnTools > 0 {
		s.reportChanges(commit)
	}
	s.refresh()
	return Event{"type": "turn_end", "status": "interrupted", "summary": "", "kept": kept != nil}
}

// giveBack fills a stopped turn's end with the messages that did not reach the
// model; the actor calls it once the turn goroutine is done.
func (s *Session) giveBack(ev Event) {
	s.mu.Lock()
	all := append([]waiting(nil), s.waiting...)
	back := append([]string{}, s.queued...)
	s.mu.Unlock()
	dropped := []string{}
	returned := []map[string]any{}
	for _, w := range all {
		if w.Mode == "steer" && !s.ag.Unqueue(w.Text) {
			continue
		}
		dropped = append(dropped, w.Text)
		returned = append(returned, imageRecords(w.data, "image")...)
	}
	s.deferred = nil
	ev["not_sent"], ev["give_back"], ev["returned_images"] = dropped, back, returned
}

// unread adds to the end of a turn that stopped on its own the steer messages
// the model never read; they leave the agent's queue, so the next message does
// not carry them.
func (s *Session) unread(ev Event) {
	s.mu.Lock()
	all := append([]waiting(nil), s.waiting...)
	s.mu.Unlock()
	var texts []string
	returned := []map[string]any{}
	for _, w := range all {
		if w.Mode == "steer" && s.ag.Unqueue(w.Text) {
			texts = append(texts, w.Text)
			returned = append(returned, imageRecords(w.data, "image")...)
		}
	}
	if len(texts) == 0 {
		return
	}
	before, _ := ev["not_sent"].([]string)
	ev["not_sent"], ev["returned_images"] = append(append([]string{}, before...), texts...), returned
}

// imageRecords are images as an interface gets them back; name, when set,
// replaces their own names.
func imageRecords(images []Image, name string) []map[string]any {
	out := []map[string]any{}
	for _, img := range images {
		enc := base64.StdEncoding.EncodeToString(img.Data)
		n := img.Name
		if name != "" {
			n = name
		}
		out = append(out, map[string]any{"name": n, "data": enc,
			"url": "data:" + http.DetectContentType(img.Data) + ";base64," + enc})
	}
	return out
}

// afterTurn runs on the actor when a turn goroutine is done: the next message
// waiting starts the next turn, or the session goes idle.
func (s *Session) afterTurn(res turnResult) {
	s.cancel = nil
	if res.interrupted != nil {
		s.giveBack(res.interrupted)
	} else if !res.ok && res.end != nil {
		s.unread(res.end)
	}
	ended := false
	end := func() {
		if res.end != nil && !ended {
			s.Emit(res.end)
			ended = true
		}
	}
	if res.ok {
		if next := s.nextWaiting(); next != nil {
			end()
			s.Emit(Event{"type": "user", "text": next.Text, "images": len(next.data), "queue_id": next.ID,
				"n": len(s.asked())})
			s.startTurn(next.Text, next.data, false)
			return
		}
	}
	if len(s.deferred) > 0 {
		end()
		texts := []string{}
		imgs := []map[string]any{}
		for _, d := range s.deferred {
			texts = append(texts, d.Text)
			imgs = append(imgs, imageRecords(d.data, "")...)
		}
		s.Emit(Event{"type": "returned", "texts": texts, "images": imgs})
	}
	s.deferred = nil
	s.mine()
	s.mu.Lock()
	s.busy, s.stopping = false, false
	s.queued, s.waiting = nil, nil
	s.mu.Unlock()
	problem := s.applyPending()
	s.refresh()
	state := s.State()
	if res.interrupted != nil {
		ev := copyEvent(res.interrupted)
		ev["state"] = state
		s.Emit(ev)
	}
	idle := Event{"type": "idle", "state": state}
	if problem != "" {
		idle["problem"] = problem
	}
	end()
	s.Emit(idle)
}

// nextWaiting is the message that starts the next turn: a steering message the
// model did not take in, else the first queued turn.
func (s *Session) nextWaiting() *waiting {
	s.mu.Lock()
	var steer *waiting
	for _, w := range s.waiting {
		if w.Mode == "steer" {
			w := w
			steer = &w
			break
		}
	}
	s.mu.Unlock()
	if steer != nil && s.ag.Unqueue(steer.Text) {
		s.mu.Lock()
		s.forgetLocked(steer.ID)
		s.mu.Unlock()
		return steer
	}
	if len(s.deferred) > 0 {
		next := s.deferred[0]
		s.deferred = s.deferred[1:]
		s.mu.Lock()
		s.forgetLocked(next.ID)
		s.mu.Unlock()
		return &next
	}
	return nil
}

// SetPending keeps a setting chosen while the model works for when it is done.
func (s *Session) SetPending(key string, value any) {
	s.mu.Lock()
	s.pending[key] = value
	s.mu.Unlock()
}

// Configure, when set, applies a setting kept by SetPending once the turn is
// over; it runs on the actor and returns what could not be done.
var Configure func(a *agent.Agent, key string, value any) error

func (s *Session) applyPending() string {
	s.mu.Lock()
	pending := s.pending
	s.pending = map[string]any{}
	s.mu.Unlock()
	apply := Configure
	if apply == nil {
		apply = func(a *agent.Agent, k string, v any) error { return configure(s.Dir, a, k, v) }
	}
	keys := []string{}
	if _, ok := pending["model"]; ok {
		keys = append(keys, "model") // the effort is the model's: set it after
	}
	for k := range pending {
		if k != "model" {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		if err := apply(s.ag, k, pending[k]); err != nil {
			return err.Error()
		}
	}
	return ""
}

// reportChanges records which files a turn changed.
func (s *Session) reportChanges(commit string) {
	if commit == "" || s.snaps.Disabled != "" {
		return
	}
	d, err := s.snaps.Diff(commit, "", 0, "")
	if err != nil {
		return
	}
	_ = s.snaps.Finish(commit, d.To)
	if len(d.Files) == 0 {
		return
	}
	files := []map[string]any{}
	for i, f := range d.Files {
		if i == 200 {
			break
		}
		files = append(files, map[string]any{"path": f.Path, "status": f.Status, "binary": f.Binary,
			"added": f.Added, "deleted": f.Deleted})
	}
	appendJournal(s.Dir, s.ag.Turn(), "changes", "files", files, "commit", commit, "to", d.To)
	s.Emit(Event{"type": "changes", "files": files, "commit": commit, "to": d.To})
}

// markOutcome keeps how the last turn ended in .state/workbench.json, for the
// workbench's inbox and for suggestions.
func (s *Session) markOutcome(status, summary string) {
	var id any
	if status == agent.StatusReplied || status == agent.StatusDone {
		id = randomID()
	}
	s.mu.Lock()
	s.suggestionTurn = id
	s.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{"outcome": status, "time": session.Now(), "turn_id": id,
		"summary": clipRunes(summary, 300)})
	_ = session.WriteJSON(filepath.Join(home.Session(s.Dir).StateDir(), "workbench.json"), raw)
}

// asked is the messages the person sent as turns.
func (s *Session) asked() []session.UserMessage {
	var out []session.UserMessage
	for _, m := range s.users.Read() {
		if !m.Queued {
			out = append(out, m)
		}
	}
	return out
}

// Config is a copy of the session's settings as of its last snapshot.
func (s *Session) Config() *config.Doc {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap.doc == nil {
		return config.NewDoc()
	}
	return s.snap.doc.Clone()
}

// attachHooks wires the person's pre_bash and post_bash hooks onto the agent and
// runs on_session_start.
func (s *Session) attachHooks(cwd string) {
	sid := filepath.Base(s.Dir)
	s.ag.PreBash = func(ctx context.Context, command string) string {
		return tool.RunHooks(ctx, hooksFor("pre_bash"), "pre_bash",
			[]tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd}, {Key: "command", Value: command}}, cwd, true)
	}
	s.ag.PostBash = func(ctx context.Context, command string, exitCode int, dur time.Duration) {
		runHookEvent("post_bash", []tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd},
			{Key: "command", Value: command}, {Key: "exit_code", Value: exitCode},
			{Key: "duration_s", Value: math.Round(dur.Seconds()*1000) / 1000}}, cwd, false)
	}
	runHookEvent("on_session_start", []tool.Field{{Key: "session", Value: sid}, {Key: "cwd", Value: cwd}}, cwd, false)
}

// publishSuggestion shows a finished suggestion while it is still for this turn.
func (s *Session) publishSuggestion(result Event) {
	s.mu.Lock()
	ok := !s.busy && result["turn"] == s.suggestionTurn && s.snap.cfg.Get("next_question").Type == gjson.True
	s.mu.Unlock()
	select {
	case <-s.quit:
		return
	default:
	}
	if ok {
		ev := Event{"type": "suggestion"}
		for k, v := range result {
			ev[k] = v
		}
		s.Emit(ev)
	}
}
