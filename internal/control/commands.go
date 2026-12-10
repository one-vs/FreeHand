package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/tool"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/snapshots"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// idle runs fn on the actor with the agent and the snapshots while no turn
// runs; while one runs it is refused.
func (s *Session) idle(fn func(a *agent.Agent, snaps *snapshots.Snapshots) error) error {
	var err error
	if derr := s.do(func() {
		if s.Busy() {
			err = refuse("This waits until the model is done.")
			return
		}
		err = fn(s.ag, s.snaps)
		s.refresh()
	}); derr != nil {
		return derr
	}
	return err
}

// listing names up to 20 files, and how many more there are.
func listing(paths []string) string {
	if len(paths) <= 20 {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:20], ", ") + fmt.Sprintf(" and %d more", len(paths)-20)
}

func changeRows(done []snapshots.Change) ([]map[string]any, []string) {
	rows := []map[string]any{}
	var paths []string
	for _, c := range done {
		rows = append(rows, map[string]any{"status": c.Status, "path": c.Path})
		paths = append(paths, c.Path)
	}
	return rows, paths
}

func restoreErr(err error) error {
	return refuse("The files could not be restored: %v", err)
}

func diffRows(d snapshots.DiffResult) []map[string]any {
	files := []map[string]any{}
	for _, f := range d.Files {
		files = append(files, map[string]any{"path": f.Path, "status": f.Status, "binary": f.Binary,
			"added": f.Added, "deleted": f.Deleted})
	}
	return files
}

// Changes is a diff of the working folder: between two checkpoints of a turn,
// or (with neither) since the person's last message.
func (s *Session) Changes(commit, to string) (Event, error) {
	// Only the snapshots come from the actor: a diff of a large folder takes a
	// while, and the end of a turn must not wait behind it.
	var snaps *snapshots.Snapshots
	off := ""
	if err := s.do(func() { snaps, off = s.snaps, s.snaps.Disabled }); err != nil {
		return nil, err
	}
	if off != "" {
		return Event{"off": off, "files": []any{}, "patch": "", "label": ""}, nil
	}
	label := ""
	if commit == "" {
		entries := snaps.Entries()
		if len(entries) == 0 {
			return Event{"files": []any{}, "patch": "", "label": ""}, nil
		}
		commit, label = entries[len(entries)-1].Commit, entries[len(entries)-1].Label
	}
	d, err := snaps.Diff(commit, to, 400_000, "")
	if err != nil {
		return nil, &Error{Msg: "The saved checkpoint for these changes could not be read, so they cannot be shown " +
			"here. The Git panel still shows the folder's uncommitted changes."}
	}
	return Event{"commit": d.Commit, "to": d.To, "files": diffRows(d), "patch": d.Patch, "cut": d.Cut,
		"label": label}, nil
}

// Undo puts the files back as they were before the person's last message; the
// model is told with the next one.
func (s *Session) Undo() (Event, error) {
	var out Event
	err := s.idle(func(a *agent.Agent, snaps *snapshots.Snapshots) error {
		s.invalidateSuggestion()
		if snaps.Disabled != "" {
			return refuse("%s", snaps.Disabled)
		}
		entries := snaps.Entries()
		if len(entries) == 0 {
			return refuse("Nothing to undo in this session.")
		}
		last, done, _, err := snaps.Undo(true, false)
		if err != nil {
			return restoreErr(err)
		}
		if last.Commit == "" {
			last = entries[len(entries)-1]
		}
		rows, paths := changeRows(done)
		if len(done) > 0 {
			a.AddNote(fmt.Sprintf("[harness] the user undid the file changes made since their message “%s”; "+
				"these files are back to their earlier state: %s.", last.Label, listing(paths)))
		}
		out = Event{"label": last.Label, "files": rows}
		return nil
	})
	return out, err
}

// RevertFiles puts some of the files back as they were before the person's
// last message (a part of Undo).
func (s *Session) RevertFiles(paths []string) (Event, error) {
	var out Event
	err := s.idle(func(a *agent.Agent, snaps *snapshots.Snapshots) error {
		s.invalidateSuggestion()
		if snaps.Disabled != "" {
			return refuse("%s", snaps.Disabled)
		}
		entries := snaps.Entries()
		if len(entries) == 0 {
			return refuse("There is no checkpoint to put these files back to.")
		}
		last := entries[len(entries)-1]
		done, err := snaps.RestorePaths(last.Commit, paths)
		if err != nil {
			return restoreErr(err)
		}
		rows, names := changeRows(done)
		if len(done) > 0 {
			a.AddNote(fmt.Sprintf("[harness] the user undid the file changes made since their message “%s”; "+
				"these files are back to their earlier state: %s.", last.Label, listing(names)))
		}
		out = Event{"label": last.Label, "files": rows}
		return nil
	})
	return out, err
}

// PutBack restores the person's own changes that a forced rewind overwrote.
func (s *Session) PutBack() (Event, error) {
	var out Event
	err := s.idle(func(a *agent.Agent, snaps *snapshots.Snapshots) error {
		s.invalidateSuggestion()
		ow := snaps.Overwritten
		if ow == nil {
			return refuse("There are no overwritten changes to put back.")
		}
		done, err := snaps.RestorePaths(ow.Commit, ow.Paths)
		if err != nil {
			return restoreErr(err)
		}
		snaps.Overwritten = nil
		rows, names := changeRows(done)
		if len(done) > 0 {
			a.AddNote("[harness] the user put back their own changes to these files: " + listing(names) + ".")
		}
		out = Event{"files": rows}
		return nil
	})
	return out, err
}

// firstLine is a message's first line.
func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

func userItemText(it json.RawMessage) string {
	g := gjson.ParseBytes(it)
	if g.Get("role").String() != "user" {
		return ""
	}
	c := g.Get("content")
	if c.Type == gjson.String {
		return c.Str
	}
	var parts []string
	for _, b := range c.Array() {
		if b.IsObject() {
			parts = append(parts, b.Get("text").String())
		}
	}
	return strings.Join(parts, " ")
}

// cutPoint is where the transcript goes back to for a message: before its item;
// -1 when a context edit took it out.
func cutPoint(items transcript.Items, rec *session.Message, text string, nth int) int {
	snippet := session.Clip(strings.TrimSpace(text), 200)
	var found []int
	for i, it := range items {
		if snippet != "" && strings.Contains(userItemText(it), snippet) {
			found = append(found, i)
		}
	}
	if rec != nil {
		for _, i := range found {
			if rec.Items <= i && i <= rec.Items+2 {
				return rec.Items
			}
		}
	}
	if len(found) == 0 {
		return -1
	}
	return found[min(nth, len(found)-1)]
}

// message is the person's message number n, its record and how many before it
// have the same first line.
func (s *Session) message(n int) (shown []session.UserMessage, records []session.Message, rec *session.Message,
	offset, nth int, ok bool) {
	shown = s.asked()
	if n < 0 || n >= len(shown) {
		return shown, nil, nil, 0, 0, false
	}
	records = session.Messages(s.Dir)
	offset = len(shown) - len(records)
	if j := n - offset; j >= 0 && j < len(records) {
		rec = &records[j]
	}
	first := firstLine(shown[n].Text)
	for _, m := range shown[:n] {
		if firstLine(m.Text) == first {
			nth++
		}
	}
	return shown, records, rec, offset, nth, true
}

// RewindPreview is what going back to before message n would do to the files.
func (s *Session) RewindPreview(n int) (Event, error) {
	var out Event
	err := s.idle(func(_ *agent.Agent, snaps *snapshots.Snapshots) error {
		_, _, rec, _, _, ok := s.message(n)
		if !ok {
			return refuse("There is no such message to go back to.")
		}
		if snaps.Disabled != "" || rec == nil || rec.Commit == nil {
			off := snaps.Disabled
			if off == "" {
				off = "No saved file checkpoint for this message."
			}
			out = Event{"files": []any{}, "off": off}
			return nil
		}
		rows, err := snaps.PreviewRestoreTo(*rec.Commit)
		var se *snapshots.Error
		if errors.As(err, &se) {
			out = Event{"files": []any{}, "off": se.Msg}
			return nil
		}
		if err != nil {
			return err
		}
		files := make([]any, len(rows))
		for i, r := range rows {
			files[i] = map[string]any{"path": r.Path, "status": r.Status, "kept": r.Kept, "conflict": r.Conflict,
				"binary": r.Binary, "added": r.Added, "deleted": r.Deleted}
		}
		out = Event{"files": files}
		return nil
	})
	return out, err
}

// Rewind goes back to before the person's message number n: the
// "conversation", the "code", or "both".
func (s *Session) Rewind(n int, what string, force bool) (Event, error) {
	var out Event
	err := s.idle(func(a *agent.Agent, snaps *snapshots.Snapshots) error {
		s.invalidateSuggestion()
		shown, records, rec, offset, nth, ok := s.message(n)
		if !ok || (what != "conversation" && what != "code" && what != "both") {
			return refuse("There is no such message to go back to.")
		}
		text := shown[n].Text
		items := a.Items()
		cut := cutPoint(items, rec, text, nth)
		var changes []snapshots.Change
		if rec != nil && rec.Commit != nil && snaps.Disabled == "" {
			changes, _ = snaps.ChangesSince(*rec.Commit)
		}
		code, talk := what == "code" || what == "both", what == "conversation" || what == "both"
		if talk && cut < 0 {
			return refuse("A context edit took this message out of the transcript; only the files can go back.")
		}
		if code && !talk && len(changes) == 0 {
			return refuse("The files have not changed since this message.")
		}
		overwritten := []string{}
		if code && rec != nil && rec.Commit != nil && len(changes) > 0 {
			done, err := snaps.RestoreTo(*rec.Commit, true, force)
			if err != nil {
				var conflict *snapshots.Conflict
				if errors.As(err, &conflict) {
					return &Error{Msg: fmt.Sprintf("The files could not be restored: %v", err)}
				}
				return restoreErr(err)
			}
			changes = done
			if snaps.Overwritten != nil {
				overwritten = append(overwritten, snaps.Overwritten.Paths...)
			}
		}
		_, paths := changeRows(changes)
		if talk {
			a.SetItems(items[:cut])
			if err := a.SaveTranscript(); err != nil {
				return err
			}
			appendJournal(s.Dir, a.Turn(), "rewind", "users", n)
			_ = a.SaveMeta()
			_ = session.SaveMessages(s.Dir, records[:max(0, min(n-offset, len(records)))])
			s.fresh = s.fresh || cut == 0
			if !code && len(changes) > 0 {
				a.AddNote("[harness] the user rewound the conversation to before one of their messages; the files " +
					"kept the changes made after it: " + listing(paths) + ".")
			}
		} else if code && len(changes) > 0 {
			a.AddNote(fmt.Sprintf("[harness] the user put the files back as they were before their message “%s”: %s.",
				clipRunes(firstLine(text), 80), listing(paths)))
		}
		files := 0
		if code {
			files = len(changes)
		}
		said := ""
		if talk {
			said = text
		}
		out = Event{"text": said, "files": files, "conversation": talk, "overwritten": overwritten}
		return nil
	})
	return out, err
}

// Branch makes a new session holding this one up to the end of the turn the
// person's message number n started; it returns the new session's folder.
func (s *Session) Branch(n int) (string, error) {
	var out string
	err := s.idle(func(a *agent.Agent, _ *snapshots.Snapshots) error {
		shown, records, _, offset, _, ok := s.message(n)
		if !ok {
			return refuse("There is no such reply to branch from.")
		}
		items := a.Items()
		kept := records[:max(0, min(n+1-offset, len(records)))]
		rewind := -1
		if n+1 < len(shown) {
			_, _, next, _, nth, _ := s.message(n + 1)
			cut := cutPoint(items, next, shown[n+1].Text, nth)
			if cut < 0 {
				return refuse("A context edit took the next message out of the transcript, so the conversation " +
					"cannot be cut after this reply.")
			}
			items = items[:cut]
			rewind = n + 1
		}
		raw, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		d, err := session.Fork(s.Dir, items, raw, rewind)
		if err != nil {
			return err
		}
		out = d
		return nil
	})
	return out, err
}

// itemSummary is one item of the transcript for the context view: what it is,
// how big, and how it starts, in any of the three APIs' shapes.
func itemSummary(it json.RawMessage) map[string]any {
	g := gjson.ParseBytes(it)
	size := utf8.RuneCount(it)
	if compact, err := json.Marshal(json.RawMessage(it)); err == nil {
		size = utf8.RuneCount(compact)
	}
	kind := "note"
	var texts []string
	if g.IsObject() {
		role, typ := g.Get("role").String(), g.Get("type").String()
		content := g.Get("content")
		types := map[string]bool{}
		for _, b := range content.Array() {
			if b.IsObject() {
				types[b.Get("type").String()] = true
			}
		}
		if !content.IsArray() {
			types = map[string]bool{}
		}
		switch {
		case typ == "reasoning" || (types["thinking"] || types["redacted_thinking"]) && !types["text"] && !types["tool_use"]:
			kind = "reasoning"
		case typ == "function_call" || role == "assistant" && (truthyJSON(g.Get("tool_calls")) || types["tool_use"]):
			kind = "call"
		case typ == "function_call_output" || role == "tool" || types["tool_result"]:
			kind = "result"
		case role == "user":
			kind = "user"
		case role == "assistant":
			kind = "assistant"
		}
		if content.Type == gjson.String {
			texts = append(texts, content.Str)
		}
		if content.IsArray() {
			for _, b := range content.Array() {
				if !b.IsObject() {
					continue
				}
				t := pyText(b.Get("text"))
				if t == "" {
					t = pyText(b.Get("content"))
				}
				if t == "" {
					t = pyText(b.Get("input.command"))
				}
				texts = append(texts, t)
			}
		}
		texts = append(texts, pyText(g.Get("output")))
		for _, part := range g.Get("summary").Array() {
			if part.IsObject() {
				texts = append(texts, pyText(part.Get("text")))
			}
		}
		if typ == "function_call" {
			args := g.Get("arguments").String()
			if args == "" {
				args = "{}"
			}
			if gjson.Valid(args) {
				if c := pyText(gjson.Get(args, "command")); c != "" {
					texts = append(texts, c)
				} else {
					texts = append(texts, args)
				}
			} else {
				texts = append(texts, args)
			}
		}
		for _, call := range g.Get("tool_calls").Array() {
			texts = append(texts, pyText(call.Get("function.arguments")))
		}
	}
	images := 0
	if size < 5_000_000 {
		raw := string(it)
		images = strings.Count(raw, `"input_image"`) + strings.Count(raw, `"image"`)
	}
	var kept []string
	for _, t := range texts {
		if t != "" {
			kept = append(kept, t)
		}
	}
	preview := clipRunes(strings.Join(strings.Fields(strings.Join(kept, " ")), " "), 160)
	if kind == "user" && strings.HasPrefix(preview, "[harness]") {
		kind = "note"
	}
	return map[string]any{"kind": kind, "chars": size, "preview": preview, "images": images}
}

func truthyJSON(r gjson.Result) bool {
	switch {
	case !r.Exists() || r.Type == gjson.Null || r.Type == gjson.False:
		return false
	case r.IsArray():
		return len(r.Array()) > 0
	case r.Type == gjson.String:
		return r.Str != ""
	}
	return true
}

// pyText is a value as text, "" when it is missing, null, false or empty.
func pyText(r gjson.Result) string {
	if !truthyJSON(r) {
		return ""
	}
	if r.Type == gjson.String {
		return r.Str
	}
	return r.Raw
}

// Context is the transcript the model edits, item by item, for looking at.
func (s *Session) Context() (Event, error) {
	var out Event
	var refused error
	err := s.do(func() {
		if s.Busy() { // the turn goroutine owns the agent
			refused = refuse("This waits until the model is done.")
			return
		}
		items := s.ag.Items()
		rows := make([]map[string]any, 0, len(items))
		total := 0
		for _, it := range items {
			r := itemSummary(it)
			total += r["chars"].(int)
			rows = append(rows, r)
		}
		if total == 0 {
			total = 1
		}
		meta := gjson.ParseBytes(s.ag.Meta())
		tokens := meta.Get("last_context_tokens").Int()
		for _, r := range rows {
			c := float64(r["chars"].(int))
			if tokens > 0 {
				r["tokens"] = int64(float64(tokens)*c/float64(total) + 0.5)
			} else {
				r["tokens"] = int64(c/4 + 0.5)
			}
		}
		out = Event{"items": rows, "tokens": tokens, "window": value(s.ag.Config().Get("context_window")),
			"path": home.Session(s.Dir).Transcript()}
	})
	if err == nil {
		err = refused
	}
	return out, err
}

// Configure sets the model, the reasoning effort or a setting of this session
// (and, for the model and effort, of new ones). Chosen while the model works,
// it is set when the turn is over.
func (s *Session) Configure(key string, v any) error {
	switch key {
	case "progress_updates", "next_question":
		if _, ok := v.(bool); !ok {
			return refuse("%s must be true or false.", key)
		}
	case "compaction":
		raw, _ := json.Marshal(v)
		if err := agent.ValidateCompaction(gjson.ParseBytes(raw)); err != nil {
			return refuse("%s", err.Error())
		}
	case "model", "reasoning_effort":
		if str, ok := v.(string); !ok || str == "" {
			return refuse("%s cannot be set here.", key)
		}
	default:
		return refuse("%s cannot be set here.", key)
	}
	if key == "reasoning_effort" {
		s.mu.Lock()
		model, _ := s.pending["model"].(string)
		doc := s.snap.doc
		s.mu.Unlock()
		if model == "" && doc != nil {
			model = doc.String("model")
		}
		offered := session.ModelEfforts(doc, model)
		good := false
		for _, e := range offered {
			if e == v {
				good = true
			}
		}
		if !good {
			if len(offered) > 0 {
				return refuse("%s takes the effort %s.", model, effortsText(offered))
			}
			return refuse("The reasoning effort of %s cannot be set.", model)
		}
	}
	var err error
	if derr := s.do(func() {
		if s.Busy() {
			s.SetPending(key, v)
			return
		}
		s.invalidateSuggestion()
		err = configure(s.Dir, s.ag, key, v)
		s.refresh()
	}); derr != nil {
		return derr
	}
	return err
}

func effortsText(offered []string) string {
	if len(offered) == 1 {
		return offered[0]
	}
	return strings.Join(offered[:len(offered)-1], ", ") + " or " + offered[len(offered)-1]
}

// configure writes a setting to the session's config.json and the agent; the
// model and effort also become those of new sessions.
func configure(dir string, a *agent.Agent, key string, v any) error {
	changes := config.NewDoc()
	if err := changes.Set(key, v); err != nil {
		return err
	}
	if key == "model" {
		model, _ := v.(string)
		if mc := session.ModelChanges(a.Config(), model); mc != nil {
			if err := changes.Update(mc); err != nil {
				return err
			}
		}
	}
	path := home.Session(dir).Config()
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, err := config.ParseDoc(raw)
	if err != nil {
		return err
	}
	if err := cfg.Update(changes); err != nil {
		return err
	}
	out, err := home.FormatJSON(cfg.Bytes(), true)
	if err != nil {
		return err
	}
	if err := session.WriteJSON(path, out); err != nil {
		return err
	}
	if err := a.Config().Update(changes); err != nil {
		return err
	}
	return config.SaveSetting(key, v)
}

// invalidateSuggestion forgets the turn a next-question suggestion was for.
func (s *Session) invalidateSuggestion() {
	s.sugg.cancel(nil)
	s.mu.Lock()
	s.suggestionTurn = nil
	s.mu.Unlock()
	path := filepath.Join(home.Session(s.Dir).StateDir(), "workbench.json")
	raw, err := os.ReadFile(path)
	if err != nil || !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return
	}
	doc, err := config.ParseDoc(raw)
	if err != nil || !doc.Has("turn_id") {
		return
	}
	doc.Delete("turn_id")
	_ = session.WriteJSON(path, doc.Bytes())
}

// Suggest answers a request for the next-question suggestion of turn.
func (s *Session) Suggest(turn string, cancel bool) Event {
	s.mu.Lock()
	current := s.suggestionTurn
	busy := s.busy
	enabled := s.snap.cfg.Get("next_question").Type == gjson.True
	s.mu.Unlock()
	if turn == "" || current != turn {
		return Event{"turn": turn, "status": "stale", "text": ""}
	}
	if cancel {
		s.sugg.cancel(&turn)
		return Event{"turn": turn, "status": "cancelled", "text": ""}
	}
	if busy || !enabled {
		return Event{"turn": turn, "status": "disabled", "text": ""}
	}
	return s.sugg.request(turn, s.Config(), History(s.Dir))
}

// Shell runs the person's own `!command` in the working folder; the model gets
// the output with the next message unless share is off.
func (s *Session) Shell(command string, share bool) (Event, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, refuse("There is no command.")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.mu.Lock()
	if s.shellCancel != nil {
		s.mu.Unlock()
		return nil, refuse("A shell command is already running. Stop it before starting another.")
	}
	s.shellCancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.shellCancel, s.active = nil, time.Now()
		s.mu.Unlock()
	}()
	var argv []string
	var dir string
	limit := 40000
	var serr error
	if err := s.do(func() {
		s.invalidateSuggestion()
		var sh proc.Shell
		if found := s.ag.ResolvedShell(); found != nil {
			sh = *found
		} else if found, err := proc.FindAuto(); err == nil {
			sh = found
		} else {
			serr = err
			return
		}
		argv = sh.Argv("-lc", command)
		dir = s.ag.Config().String("workdir")
		if n := int(s.ag.Config().Get("tool_output_max_chars").Int()); n > 0 {
			limit = n
		}
	}); err != nil {
		return nil, err
	}
	if serr != nil {
		return nil, &Error{Msg: serr.Error()}
	}
	if dir == "" {
		dir = s.Cwd
	}
	s.Emit(Event{"type": "shell_start", "command": command})
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	code, killed, err := proc.Run(ctx, cmd)
	if err != nil {
		return nil, &Error{Msg: err.Error()}
	}
	output := tool.TruncateMiddle(out.String(), limit, "")
	if killed {
		output += "\n[stopped]"
	}
	if share {
		shared := fmt.Sprintf("I ran this command myself:\n$ %s\n%s\n[exit %d]", command,
			strings.TrimRight(output, " \t\r\n"), code)
		if err := s.do(func() {
			if s.Busy() {
				s.ag.QueueMessage(shared, nil)
			} else if err := s.ag.AddUserContext(shared); err == nil {
				s.refresh()
			}
		}); err != nil {
			return nil, err
		}
	}
	ev := Event{"type": "shell", "command": command, "rc": code,
		"output": clip(strings.TrimRight(output, "\n"), 20000), "shared": share}
	s.Emit(ev)
	return ev, nil
}

// Fresh reports that the session has no turns yet: its first message carries
// the context block.
func (s *Session) Fresh() bool {
	var fresh bool
	if s.do(func() { fresh = s.fresh }) != nil {
		return false
	}
	return fresh
}

// SetMCP names the MCP servers the first message's context lists, and, when
// refresh is not "", adds it as a note to the next message.
func (s *Session) SetMCP(names []string, refresh string) {
	s.mu.Lock()
	s.mcp = append([]string(nil), names...)
	s.mu.Unlock()
	if refresh != "" {
		_ = s.do(func() { s.ag.AddNote(refresh) })
	}
}

func (s *Session) mcpNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.mcp...)
}

// CredentialsProblem is why the session cannot reach its model, or "".
func (s *Session) CredentialsProblem() string {
	var p string
	_ = s.do(func() { p = session.CredentialsProblem(s.ag.Config()) })
	return p
}
