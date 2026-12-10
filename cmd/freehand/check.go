package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/assets"
	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// checkModel is the model a check on the ChatGPT sign-in runs with, when the
// account offers it and --model names none.
const checkModel = "gpt-6.1-sol"

const checkTask = "This is a connectivity check of the Freehand harness. Call the bash tool with command " +
	"'echo freehand-check && cat check_token.txt' right now, then reply with its output."

// toolOutputs is what the tools returned in a transcript of provider's format.
func toolOutputs(items []gjson.Result, provider string) []string {
	var out []string
	for _, it := range items {
		switch provider {
		case config.ProviderResponses:
			if it.Get("type").String() == "function_call_output" {
				out = append(out, it.Get("output").String())
			}
		case config.ProviderAnthropic:
			if it.Get("role").String() == "user" && it.Get("content").IsArray() {
				for _, b := range it.Get("content").Array() {
					if b.Get("type").String() == "tool_result" {
						out = append(out, b.Get("content").String())
					}
				}
			}
		default:
			if it.Get("role").String() == "tool" {
				out = append(out, it.Get("content").String())
			}
		}
	}
	return out
}

// cmdCheck is a live check of a provider, a service preset or the ChatGPT
// sign-in: the model list, then a tiny agent run in a temporary folder that
// streams, calls bash and goes on after the tool's result.
func (a *app) cmdCheck(args *args) int {
	ok := true
	report := func(passed bool, text string) {
		ok = ok && passed
		mark := "✓"
		if !passed {
			mark = "✗"
		}
		a.printf("  %s %s", mark, text)
	}
	ctx, stop := a.interruptContext()
	defer stop()

	service := args.str("service")
	preset := config.NewDoc()
	if s, found := config.ServiceByID(service); found {
		_ = preset.Set("provider", s.Provider)
		settings, err := config.ServiceSettings(service, nil, "")
		if err != nil { // an Azure resource: only the person can name it
			if args.str("api_base") == "" {
				a.errorf("%v Pass --api-base with the service's address.", err)
				return 2
			}
			settings = config.NewDoc()
			if s.APIKeyEnv != "" {
				_ = settings.Set("api_key_env", s.APIKeyEnv)
			}
			if s.Model != "" {
				_ = settings.Set("model", s.Model)
			}
		}
		for _, k := range settings.Keys() {
			_ = preset.SetRaw(k, []byte(settings.Get(k).Raw))
		}
	}
	modelArg := orStr(args.str("model"), args.str("session_model"))
	overrides := config.NewDoc()
	for _, kv := range [][3]string{{"provider", args.str("provider"), preset.Get("provider").String()},
		{"api_base", args.str("api_base"), preset.Get("api_base").String()},
		{"api_key_env", args.str("api_key_env"), preset.Get("api_key_env").String()},
		{"model", modelArg, preset.Get("model").String()}} {
		if v := orStr(kv[1], kv[2]); v != "" {
			_ = overrides.Set(kv[0], v)
		}
	}
	if mode := preset.Get("auth").String(); mode != "" {
		_ = overrides.Set("auth", mode)
	}
	cfg, err := session.NewConfig(a.cwd, false, overrides)
	if err != nil {
		a.errorf("%v", err)
		return 2
	}
	effort := args.str("effort")
	provName := orStr(cfg.Get("provider").String(), config.ProviderResponses)
	store := auth.NewStore()
	acct, _ := store.Active()
	chatgptBase := config.DefaultsOf(config.ProviderResponses).APIBase
	useChatGPT := provName == config.ProviderResponses &&
		strings.TrimRight(cfg.Get("api_base").String(), "/") == strings.TrimRight(chatgptBase, "/") &&
		acct != nil && acct.RefreshToken != "" && !overrides.Get("api_key_env").Exists()
	var model string
	if useChatGPT {
		a.printf("Freehand %s check: Sign in with ChatGPT as %s", Version, orStr(acct.Email, acct.Subject))
		a.printf("  Using ChatGPT plan · Manage usage: %s", auth.UsageURL)
		a.printf("  This sends a few small requests on your ChatGPT plan.")
		token, err := store.AccessToken(ctx, false)
		var models []auth.Model
		if err == nil {
			models, err = store.ListModels(ctx, token, chatgptBase)
		}
		if err != nil {
			report(false, fmt.Sprintf("listing models failed: %v", err))
			return 1
		}
		var slugs []string
		for _, m := range models {
			slugs = append(slugs, m.Slug)
		}
		report(len(slugs) > 0, fmt.Sprintf("%d models available: %s", len(slugs), orStr(strings.Join(slugs[:min(12, len(slugs))], ", "), "none")))
		model = modelArg
		if model == "" && contains(slugs, checkModel) {
			model = checkModel
		} else if model == "" && len(slugs) > 0 {
			model = slugs[0]
		}
		if model == "" {
			return 1
		}
		_ = cfg.Set("auth", "chatgpt")
	} else {
		if problem := session.CredentialsProblem(cfg); problem != "" {
			a.errorf("%s", problem)
			return 1
		}
		base := cfg.Get("api_base").String()
		key := auth.APIKey(cfg.Get("api_key_env").String())
		a.printf("Freehand %s check: %s at %s", Version, provName, base)
		listed, err := session.RefreshModels(ctx, key, base, provName)
		var slugs []string
		for _, m := range listed {
			if m.Slug != "" {
				slugs = append(slugs, m.Slug)
			}
		}
		if err != nil {
			a.printf("  · model list skipped (%v)", err)
		} else {
			report(len(slugs) > 0, fmt.Sprintf("%d models listed (sample: %s)", len(slugs),
				orStr(strings.Join(slugs[:min(6, len(slugs))], ", "), "none")))
		}
		model = cfg.Get("model").String()
		if model == "" && len(slugs) > 0 {
			model = slugs[0]
		}
		if model == "" {
			a.errorf("Pass --model MODEL (none configured and model list returned none).")
			return 1
		}
	}
	a.printf("  model for the run: %s (reasoning effort %s)", model, effort)
	_ = cfg.Set("model", model)
	_ = cfg.Set("reasoning_effort", effort)
	_ = cfg.Set("max_turns", 6)

	run, err := a.checkRun(cfg)
	if err != nil {
		a.errorf("The check could not run: %v", err)
		return 1
	}
	done := run.meta.Get("status").String() == "done"
	calls := run.meta.Get("model_calls").Int()
	detail := ""
	if !done {
		detail = " — " + session.Clip(orStr(run.meta.Get("finish_summary").String(), run.err), 600)
	}
	report(done, fmt.Sprintf("agent run: status %s after %d model calls%s", run.meta.Get("status").String(), calls, detail))
	report(run.events["response.completed"] >= 1 && run.events["response.output_item.done"] >= 1,
		fmt.Sprintf("streaming: %d completed responses, %d events", run.events["response.completed"], run.total))
	bashRan := false
	for _, o := range toolOutputs(run.items, provName) {
		bashRan = bashRan || strings.Contains(o, "freehand-check")
	}
	report(bashRan, "function tool call (bash) accepted and executed")
	if useChatGPT {
		developer := 0
		for _, it := range run.items {
			if it.Get("role").String() == "developer" {
				developer++
			}
		}
		report(developer > 0 && done && calls >= 2,
			fmt.Sprintf("developer-role status messages accepted (%d in the transcript)", developer))
	}
	report(done && calls >= 2, fmt.Sprintf("multi-turn tool + status round trip accepted (%d model calls)", calls))
	a.printf("  tokens: input %s (cached %s), output %s", commas(run.meta.Get("input_tokens").Int()),
		commas(run.meta.Get("cached_tokens").Int()), commas(run.meta.Get("output_tokens").Int()))
	if ok && run.rc == 0 {
		a.printf("All checks passed.")
		return 0
	}
	a.printf("Some checks failed.")
	return 1
}

// checkResult is what the check's agent run did.
type checkResult struct {
	rc     int
	err    string
	meta   gjson.Result
	items  []gjson.Result
	events map[string]int // stream events by name
	total  int
}

// checkRun runs the check task with cfg in a temporary folder that is removed
// afterwards, so the check leaves no session behind.
func (a *app) checkRun(cfg *config.Doc) (*checkResult, error) {
	dir, err := os.MkdirTemp("", "freehand-check-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	sdir, work := filepath.Join(dir, "session"), filepath.Join(dir, "work")
	for _, d := range []string{sdir, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return nil, err
		}
	}
	_ = cfg.Set("workdir", work)
	_ = cfg.Set("project_instructions", false)
	files := map[string]string{filepath.Join(work, "check_token.txt"): "ok\n",
		filepath.Join(sdir, "prompt.md"): assets.Prompt,
		filepath.Join(sdir, "task.md"):   session.ContextBlock(work, 0, false, nil) + checkTask + "\n"}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return nil, err
		}
	}
	if err := config.WriteSessionConfig(filepath.Join(sdir, "config.json"), cfg); err != nil {
		return nil, err
	}
	ag, err := agent.New(sdir)
	if err != nil {
		return nil, err
	}
	defer ag.Close()
	res := &checkResult{events: map[string]int{}}
	ag.Observer = func(ev agent.Event) {
		if ev.Kind == "stream" {
			res.events[gjson.GetBytes(ev.Data, "event").String()]++
			res.total++
		}
	}
	ctx, stop := a.interruptContext()
	defer stop()
	rc, err := ag.Run(ctx)
	res.rc = rc
	if err != nil {
		res.rc, res.err = 1, err.Error()
	}
	res.meta = gjson.ParseBytes(ag.Meta())
	res.items = session.TranscriptItems(sdir)
	return res, nil
}
