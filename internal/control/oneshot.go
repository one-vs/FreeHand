package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/export"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/one-vs/freehand-go/internal/tool"
)

// One model call outside the session's own loop: no tools, no hooks, nothing
// written to the transcript, and its tokens are not in the session's cost.

// oneShot is the answer of one call: the reply text, how many tools the model
// asked for (a call that asks for one is not used) and the response status.
type oneShot struct {
	reply  string
	calls  int
	status string
}

func userTextItem(format, text string) json.RawMessage {
	t, _ := json.Marshal(text)
	switch format {
	case config.ProviderChat:
		return json.RawMessage(`{"role": "user", "content": ` + string(t) + `}`)
	case config.ProviderAnthropic:
		return json.RawMessage(`{"role": "user", "content": [{"type": "text", "text": ` + string(t) + `}]}`)
	}
	return json.RawMessage(`{"type": "message", "role": "user", "content": [{"type": "input_text", "text": ` +
		string(t) + `}]}`)
}

// oneShotCredentials signs a call the way the session's own calls are signed.
func oneShotCredentials(cfg *config.Doc) func(ctx context.Context, force bool) (provider.Credentials, error) {
	return func(ctx context.Context, force bool) (provider.Credentials, error) {
		mode := cfgStr(cfg, "auth")
		if mode == "" {
			mode = "auto"
		}
		wrap := func(err error) error {
			if errors.Is(err, auth.ErrNeedLogin) {
				return errors.Join(provider.ErrNeedLogin, err)
			}
			return err
		}
		if mode == "google" {
			tok, err := auth.GoogleToken(ctx, force)
			if err != nil {
				return provider.Credentials{}, wrap(err)
			}
			return provider.Credentials{Token: tok, Kind: "google"}, nil
		}
		if PlanSigns(cfg) {
			tok, err := auth.NewStore().AccessToken(ctx, force)
			if err != nil {
				return provider.Credentials{}, wrap(err)
			}
			return provider.Credentials{Token: tok, Kind: "chatgpt"}, nil
		}
		if mode == "auto" || mode == "api_key" {
			env := cfgStr(cfg, "api_key_env")
			if env == "" {
				env = config.DefaultsOf(providerOf(cfg)).APIKeyEnv
			}
			if key := auth.APIKey(env); key != "" {
				return provider.Credentials{Token: key, Kind: "api_key"}, nil
			}
		}
		return provider.Credentials{Kind: "none"}, nil
	}
}

// askOnce sends text with prompt to the model cfg names, once.
func askOnce(ctx context.Context, cfg *config.Doc, prompt, text string) (oneShot, error) {
	format := providerOf(cfg)
	p, err := provider.New(format)
	if err != nil {
		return oneShot{}, err
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	req := &provider.Request{Items: []json.RawMessage{userTextItem(format, text)}, Prompt: prompt,
		Tools: []json.RawMessage{}, Config: cfg, SessionID: hex.EncodeToString(id[:]),
		UserAgent: "freehand/" + agent.Version}
	req.Hooks.Credentials = oneShotCredentials(cfg)
	resp, err := p.Call(ctx, req, func(provider.Event) {})
	if err != nil {
		return oneShot{}, err
	}
	_, calls, reply := p.Digest(resp, false)
	return oneShot{reply: reply, calls: len(calls), status: resp.Status}, nil
}

// ---- titles ------------------------------------------------------------------------------------------------- //

const titlePrompt = "You name conversations. Given the start of one, reply with a title for it and nothing else: at most " +
	"six words, in the language the person writes in, without quotes, Markdown or a full stop. Do not " +
	"call a tool."

// AutoTitles reports whether sessions are named after their first exchange.
func AutoTitles() bool {
	return config.LoadSettings().Get("session_titles").String() != "off"
}

var titleLabel = regexp.MustCompile(`(?i)^(title|标题)\s*[:：]\s*`)

// cleanTitle takes the title out of a reply: the first line, without Markdown,
// quotes, a "Title:" label or a full stop, at most 80 characters.
func cleanTitle(reply string) string {
	line := ""
	for _, x := range strings.Split(strings.TrimSpace(reply), "\n") {
		if strings.TrimSpace(x) != "" {
			line = x
			break
		}
	}
	for range 2 {
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "#")
		line = strings.TrimSpace(line)
		line = strings.Trim(line, "*_`\"'“”‘’「」『』")
		line = strings.TrimSpace(line)
		line = titleLabel.ReplaceAllString(line, "")
	}
	line = strings.TrimRight(line, ".。!！")
	line = strings.TrimFunc(line, unicode.IsSpace)
	if r := []rune(line); len(r) > 80 {
		line = string(r[:80])
	}
	return line
}

func sessionTitle(d string) string {
	info, _ := session.ReadInfo(d)
	if !info.Named {
		return ""
	}
	return info.Title
}

// autoTitle names session d after its first exchange with one small call to its
// own model and keeps the name. Nothing is done when the person named it, or when
// the call fails.
func autoTitle(ctx context.Context, d string) string {
	if sessionTitle(d) != "" {
		return ""
	}
	asked, said := "", ""
	for _, e := range export.Timeline(d) {
		if asked == "" && e.Kind == "user" && !e.Queued {
			asked = e.Text
		}
		if said == "" && e.Kind == "assistant" {
			said = e.Text
		}
	}
	asked, said = strings.TrimSpace(asked), strings.TrimSpace(said)
	if asked == "" {
		return ""
	}
	raw, err := home.ReadFile(filepath.Join(d, "config.json"))
	if err != nil {
		return ""
	}
	cfg, err := config.ParseDoc(raw)
	if err != nil {
		return ""
	}
	tmp, err := os.MkdirTemp("", "freehand-title-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(tmp)
	for k, v := range map[string]any{"workdir": tmp, "reasoning_effort": "low", "max_turns": 1,
		"status_line": false, "progress_updates": false} {
		_ = cfg.Set(k, v)
	}
	text := "The person wrote:\n" + clipRunes(asked, 2000)
	if said != "" {
		text += "\n\nThe reply began:\n" + clipRunes(said, 1000)
	}
	got, err := askOnce(ctx, cfg, titlePrompt, text)
	if err != nil {
		return ""
	}
	title := cleanTitle(got.reply)
	if title == "" || got.calls > 0 || sessionTitle(d) != "" {
		return "" // named by the person meanwhile: theirs stays
	}
	if session.SetTitle(d, title) != nil {
		return ""
	}
	return title
}

// name gives the session a title from its first exchange, once per opening.
func (s *Session) name() {
	defer s.bg.Done()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-s.quit:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer cancel()
	if title := autoTitle(ctx, s.Dir); title != "" {
		s.Emit(Event{"type": "title", "title": title})
	}
}

// ---- hooks -------------------------------------------------------------------------------------------------- //

// hooksFor is the person's hooks for event (config.json "hooks"; never a
// repository's).
func hooksFor(event string) []tool.Hook {
	raw := config.LoadSettings().GetPath(config.Path("hooks", event))
	if !raw.Exists() {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(raw.Raw), &v) != nil {
		return nil
	}
	return tool.ParseHooks(v)
}

func runHookEvent(event string, payload []tool.Field, cwd string, blocking bool) string {
	hooks := hooksFor(event)
	if len(hooks) == 0 {
		return ""
	}
	return tool.RunHooks(context.Background(), hooks, event, payload, cwd, blocking)
}
