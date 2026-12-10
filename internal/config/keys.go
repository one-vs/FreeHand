package config

import (
	"fmt"
	"sort"
	"strings"

	"github.com/tidwall/gjson"
)

// Where a key is set.
const (
	// InSettings: the user's config.json under the home directory.
	InSettings = "settings"
	// InSession: a session's own config.json.
	InSession = "session"
	// InBoth: the user's config.json, from which new sessions take it; a
	// session's config.json can change it for that session.
	InBoth = "settings, session"
)

// Key is one config key the program knows.
type Key struct {
	// Path is the key, with a dot between an object and its field
	// ("vg.run"); in the file it is written as nested objects.
	Path string
	// Type is the JSON type the key takes.
	Type string
	// Default is the value used when the key is absent, as JSON or a short
	// phrase; "" when absence has no value of its own.
	Default string
	// Where is the file the key is set in: InSettings, InSession or InBoth.
	Where string
	// Open marks an object whose fields are free-form (names chosen by the
	// person, such as MCP servers or folders): they are never reported.
	Open bool
	// Doc is a one-line description.
	Doc string
}

// Keys are all the config keys, in the order they are documented.
var Keys = []Key{
	// Connection and model.
	{Path: "provider", Type: "string", Default: `"openai-responses"`, Where: InBoth,
		Doc: "API of the model: openai-responses, anthropic, openai-chat or copilot; also the native format of transcript.json"},
	{Path: "model", Type: "string", Default: "the provider's default model", Where: InBoth,
		Doc: "model name sent to the API"},
	{Path: "api_base", Type: "string", Default: "the provider's base URL", Where: InBoth,
		Doc: "base URL of the API including the version, for example https://api.openai.com/v1"},
	{Path: "api_key_env", Type: "string", Default: "the provider's variable, e.g. OPENAI_API_KEY", Where: InBoth,
		Doc: "environment variable holding the API key; unset means no key (for example behind a proxy)"},
	{Path: "auth", Type: "string", Default: `"auto"`, Where: InBoth,
		Doc: "auto, chatgpt, api_key, google or none: auto uses the ChatGPT sign-in (`freehand login`) when there is one, else the API key, else no Authorization header"},
	{Path: "reasoning_effort", Type: "string", Default: `"high"`, Where: InBoth,
		Doc: "reasoning effort of every model call (low, medium, high, or a level the model offers)"},
	{Path: "reasoning_summary", Type: "string|null", Default: "null; \"auto\" in interactive sessions", Where: InSession,
		Doc: "auto, concise or detailed: ask for reasoning summaries to show; null asks for none"},
	{Path: "service_tier", Type: "string|null", Default: "null", Where: InBoth,
		Doc: "openai-responses: processing tier sent unchanged, e.g. priority; null omits the field"},
	{Path: "context_window", Type: "number|null", Default: "the model's known window", Where: InBoth,
		Doc: "the model's context window in tokens, for the status line and compaction"},
	{Path: "max_output_tokens", Type: "number|null", Default: "null", Where: InBoth,
		Doc: "cap on output tokens per model call; null means no cap"},
	{Path: "request_extra", Type: "object|null", Default: "null", Where: InBoth, Open: true,
		Doc: "openai-chat: extra request fields for the service, e.g. {\"reasoning\": {\"effort\": \"high\"}}"},
	{Path: "send_reasoning", Type: "string|bool", Default: `"auto"`, Where: InSession,
		Doc: "openai-chat: auto, true or false: send earlier reasoning back where the model expects it"},
	{Path: "stream", Type: "bool", Default: "true", Where: InSession,
		Doc: "stream responses as server-sent events; always on with a ChatGPT sign-in"},
	{Path: "prompt_cache_key", Type: "bool", Default: "true", Where: InSession,
		Doc: "send the session ID as prompt_cache_key so every turn of a session reaches the same prompt cache"},
	{Path: "parallel_tool_calls", Type: "bool", Default: "true", Where: InSession,
		Doc: "let the model emit several tool calls in one turn (they run in order)"},
	{Path: "keep_reasoning_items", Type: "bool", Default: "true", Where: InSession,
		Doc: "keep encrypted reasoning items in the transcript for continuity of reasoning across turns"},
	{Path: "accounts", Type: "object|null", Default: "null", Where: InSession, Open: true,
		Doc: "gateway prefix to account, e.g. {\"gw-\": \"team-a\"} requests gw-gpt-x as gw/gpt-x@team-a"},
	{Path: "mid_turn_steering", Type: "bool|string", Default: "on for steerable models at api.openai.com", Where: InSession,
		Doc: "openai-responses: true/\"on\" or false/\"off\": deliver messages typed during a turn over a WebSocket"},
	{Path: "lora_adapter", Type: "string", Default: "", Where: InSession,
		Doc: "openai-chat with a local inference engine: LoRA adapter to request"},
	{Path: "kv_retry_max", Type: "number", Default: "3", Where: InSession,
		Doc: "openai-chat with a local inference engine: retries of an HTTP 507 (KV cache exhausted), 0-100"},
	{Path: "model_options", Type: "object", Default: "", Where: InBoth, Open: true,
		Doc: "per-model settings applied when switching to that model: {\"<model>\": {\"reasoning_effort\": ..., \"context_window\": ...}}"},
	{Path: "model_defaults", Type: "object", Default: "written when a session is created", Where: InSession, Open: true,
		Doc: "the connection's values that a model switch returns to when model_options has none for the new model"},
	{Path: "model_catalog_url", Type: "string", Default: `"https://models.dev/api.json"`, Where: InSettings,
		Doc: "catalog that `freehand models --sync` reads context windows, limits and prices from"},
	{Path: "gateway", Type: "object|null", Default: "null", Where: InBoth,
		Doc: "an LLM gateway in front of several providers; Claude models go to the Messages API, Gemini to Chat Completions, the rest to the Responses API"},
	{Path: "gateway.api_base", Type: "string", Default: "", Where: InBoth,
		Doc: "base URL of the gateway; the gateway is used only when this is set"},
	{Path: "gateway.api_key_env", Type: "string", Default: "", Where: InBoth,
		Doc: "environment variable holding the gateway's key"},
	{Path: "gateway.anthropic_api_base", Type: "string", Default: "api_base without /v1", Where: InBoth,
		Doc: "base URL for Claude models behind the gateway"},
	{Path: "gateway.accounts", Type: "object", Default: "", Where: InBoth, Open: true,
		Doc: "gateway prefix to account, as the key accounts"},
	{Path: "connections", Type: "object", Default: "", Where: InSettings, Open: true,
		Doc: "saved connection profiles by ID (name, config, models), managed by the web settings"},
	{Path: "active_connection", Type: "string", Default: `"current"`, Where: InSettings,
		Doc: "ID of the connection profile new sessions use"},
	{Path: "connection_id", Type: "string", Default: "written when a session is created", Where: InSession,
		Doc: "the connection profile the session was started with"},

	// Retries and timeouts.
	{Path: "request_max_retries", Type: "number", Default: "4", Where: InBoth,
		Doc: "HTTP request retries, 0-100"},
	{Path: "stream_max_retries", Type: "number", Default: "5", Where: InBoth,
		Doc: "stream reconnection retries per transport, 0-100"},
	{Path: "stream_idle_timeout_ms", Type: "number", Default: "300000", Where: InBoth,
		Doc: "milliseconds without response data before reconnecting"},
	{Path: "unbounded_connection_retries", Type: "bool", Default: "true", Where: InBoth,
		Doc: "keep waiting for a lost network until cancelled"},
	{Path: "retry_budget_s", Type: "number|null", Default: "null", Where: InBoth,
		Doc: "cap on the accumulated retry waits of one model call, in seconds; null uses the retry counts"},

	// The agent loop.
	{Path: "max_turns", Type: "number|null", Default: "1000; null in interactive sessions", Where: InSession,
		Doc: "maximum loop iterations per run or message; null means unlimited"},
	{Path: "max_cost_usd", Type: "number|null", Default: "null", Where: InSession,
		Doc: "stop when the accumulated cost exceeds this many US dollars; null means unlimited"},
	{Path: "pricing_per_token", Type: "object|null", Default: "the model's built-in price", Where: InSession,
		Doc: "USD per token for the cost shown; null uses the built-in price of the model, or shows no cost for an unknown model"},
	{Path: "pricing_per_token.input", Type: "number", Default: "", Where: InSession,
		Doc: "price of an input token"},
	{Path: "pricing_per_token.cached_input", Type: "number", Default: "", Where: InSession,
		Doc: "price of a cached input token"},
	{Path: "pricing_per_token.output", Type: "number", Default: "", Where: InSession,
		Doc: "price of an output token"},
	{Path: "pricing_per_token.cache_write", Type: "number", Default: "the input price", Where: InSession,
		Doc: "price of writing a token to the prompt cache"},
	{Path: "pricing_per_token.long_above", Type: "number", Default: "", Where: InSession,
		Doc: "input tokens above which the long prices apply"},
	{Path: "pricing_per_token.long", Type: "object", Default: "", Where: InSession,
		Doc: "prices for long requests, with the same fields as pricing_per_token"},
	{Path: "pricing_per_token.long.input", Type: "number", Default: "", Where: InSession,
		Doc: "price of an input token in a long request"},
	{Path: "pricing_per_token.long.cached_input", Type: "number", Default: "", Where: InSession,
		Doc: "price of a cached input token in a long request"},
	{Path: "pricing_per_token.long.output", Type: "number", Default: "", Where: InSession,
		Doc: "price of an output token in a long request"},
	{Path: "pricing_per_token.long.cache_write", Type: "number", Default: "", Where: InSession,
		Doc: "price of a cache write in a long request"},
	{Path: "status_line", Type: "bool", Default: "true", Where: InSession,
		Doc: "print a one-line status (turn, context, tokens, cost, time) after every turn"},
	{Path: "progress_updates", Type: "bool", Default: "false; true in interactive sessions", Where: InBoth,
		Doc: "progress instructions to the model and bounded silence reminders"},
	{Path: "next_question", Type: "bool", Default: "false", Where: InBoth,
		Doc: "after a turn, suggest the next message in the web page"},
	{Path: "profile", Type: "string", Default: `"cloud"`, Where: InSession,
		Doc: "agent profile: cloud, or local-engine for a small local model (append-only transcript, checkpoints, output filter)"},
	{Path: "output_filter", Type: "object", Default: "the profile's filter", Where: InSession,
		Doc: "filter of long bash output, over the profile's defaults; any field set turns it on"},
	{Path: "output_filter.patterns", Type: "array", Default: "", Where: InSession,
		Doc: "regular expressions marking error lines"},
	{Path: "output_filter.low_patterns", Type: "array", Default: "", Where: InSession,
		Doc: "regular expressions marking lines kept after the error lines"},
	{Path: "output_filter.ignore", Type: "array", Default: "", Where: InSession,
		Doc: "regular expressions of spans removed before matching"},
	{Path: "output_filter.context", Type: "number", Default: "", Where: InSession,
		Doc: "lines kept before and after a marked line"},
	{Path: "output_filter.max_chars", Type: "number", Default: "", Where: InSession,
		Doc: "characters above which the output is cut by priority"},
	{Path: "output_filter.max_lines", Type: "number", Default: "", Where: InSession,
		Doc: "lines above which the output is cut by priority"},
	{Path: "output_filter.max_bytes", Type: "number", Default: "", Where: InSession,
		Doc: "bytes above which the output is cut by priority"},
	{Path: "output_filter.priority_share", Type: "number", Default: "", Where: InSession,
		Doc: "largest share of each limit given to marked lines and their context"},
	{Path: "output_filter.command", Type: "string|array", Default: "", Where: InSession,
		Doc: "external filter command reading the output on stdin and writing the kept text"},
	{Path: "output_filter.timeout", Type: "number", Default: "", Where: InSession,
		Doc: "seconds the external filter may run"},
	{Path: "compaction", Type: "object", Default: "off", Where: InBoth,
		Doc: "opt-in summary of older context when the context grows large"},
	{Path: "compaction.enabled", Type: "bool", Default: "false", Where: InBoth,
		Doc: "turn compaction on"},
	{Path: "compaction.threshold_tokens", Type: "number|null", Default: "context_window minus reserve_tokens", Where: InBoth,
		Doc: "context size that starts a compaction"},
	{Path: "compaction.reserve_tokens", Type: "number", Default: "16384", Where: InBoth,
		Doc: "tokens kept free below the context window"},
	{Path: "compaction.keep_recent_tokens", Type: "number", Default: "20000", Where: InBoth,
		Doc: "most recent tokens kept verbatim"},
	{Path: "compaction.model_overrides", Type: "object", Default: "", Where: InBoth, Open: true,
		Doc: "per \"provider/model\" overrides of the compaction fields"},

	// Commands and tools.
	{Path: "workdir", Type: "string", Default: "the folder the session was started in", Where: InSession,
		Doc: "working directory of bash and the base of relative paths"},
	{Path: "shell", Type: "string", Default: `"auto"`, Where: InSession,
		Doc: "shell of the bash tool: auto, bash, pwsh or powershell"},
	{Path: "bash_timeout_s", Type: "number", Default: "120", Where: InBoth,
		Doc: "seconds before a command is killed, unless the call gives its own timeout"},
	{Path: "tool_output_max_chars", Type: "number", Default: "40000", Where: InSession,
		Doc: "a longer tool result is cut in the middle in the transcript; the full text is kept under log/outputs/"},
	{Path: "image_max_bytes", Type: "number", Default: "4000000", Where: InSession,
		Doc: "written to new session configs; images are limited to 4,000,000 bytes whatever its value"},
	{Path: "shell_environment_policy", Type: "object|null", Default: "null (all variables)", Where: InBoth,
		Doc: "which environment variables commands get"},
	{Path: "shell_environment_policy.inherit", Type: "string", Default: `"all"`, Where: InBoth,
		Doc: "all, core or none: the variables to start from"},
	{Path: "shell_environment_policy.ignore_default_excludes", Type: "bool", Default: "true", Where: InBoth,
		Doc: "false drops variables named like *KEY*, *SECRET* or *TOKEN*"},
	{Path: "shell_environment_policy.exclude", Type: "array", Default: "", Where: InBoth,
		Doc: "glob patterns of variable names to drop"},
	{Path: "shell_environment_policy.include_only", Type: "array", Default: "", Where: InBoth,
		Doc: "glob patterns: when set, only matching variables are kept"},
	{Path: "shell_environment_policy.set", Type: "object", Default: "", Where: InBoth,
		Doc: "variables to add or override; null values are ignored"},
	{Path: "hooks", Type: "object", Default: "", Where: InSettings,
		Doc: "commands run on events; each event takes a command, {\"command\", \"timeout_s\"} or a list of them"},
	{Path: "hooks.pre_bash", Type: "string|object|array", Default: "", Where: InSettings,
		Doc: "before each command; a hook that fails blocks the command, and its stderr (else stdout) is the reason given to the model"},
	{Path: "hooks.post_bash", Type: "string|object|array", Default: "", Where: InSettings,
		Doc: "after each command"},
	{Path: "hooks.post_turn", Type: "string|object|array", Default: "", Where: InSettings,
		Doc: "after each turn"},
	{Path: "hooks.on_session_start", Type: "string|object|array", Default: "", Where: InSettings,
		Doc: "when a session starts"},
	{Path: "mcp_servers", Type: "object", Default: "", Where: InSettings, Open: true,
		Doc: "MCP servers by name: {\"command\", \"args\", \"env\", \"cwd\", \"persistent\"} or {\"url\", \"headers\"}"},
	{Path: "projects", Type: "object", Default: "", Where: InSettings, Open: true,
		Doc: "folder to \"trusted\" or \"untrusted\": whether the folder's instruction files and skills are used"},
	{Path: "project_instructions", Type: "bool", Default: "whether the folder is trusted", Where: InSession,
		Doc: "read the project's instruction files into the prompt"},
	{Path: "project_scripts", Type: "object", Default: "", Where: InSettings, Open: true,
		Doc: "folder to the person's own commands shown for it in the web page"},

	// Executors and workspaces.
	{Path: "executor", Type: "string", Default: `"local"`, Where: InBoth,
		Doc: "where commands run: local, or wsl (a sandbox in a WSL2 distribution, Windows); config.json sets it for swarm agents and the vg workspace, a session's config.json for that session"},
	{Path: "wsl", Type: "object", Default: "", Where: InBoth,
		Doc: "the wsl executor; set where executor is set"},
	{Path: "wsl.distro", Type: "string", Default: "the default distribution", Where: InBoth,
		Doc: "WSL distribution the commands run in"},
	{Path: "wsl.network", Type: "string", Default: `"host"`, Where: InBoth,
		Doc: "host, or none for commands without network"},
	{Path: "wsl.sandbox", Type: "bool", Default: "true", Where: InBoth,
		Doc: "false runs commands with plain bash, the whole distribution visible (debugging only)"},
	{Path: "wsl.max_parallel", Type: "number", Default: "16", Where: InBoth,
		Doc: "commands running at once in the distribution"},
	{Path: "wsl.worktree_root", Type: "bool|string", Default: "unset (next to the repository)", Where: InSettings,
		Doc: "with executor wsl: put swarm worktrees in the distribution's file system; true is ~/.freehand/worktrees, a string a Linux path"},
	{Path: "workspace", Type: "string", Default: `"worktree"`, Where: InBoth,
		Doc: "workspace of -p and swarm: worktree (-p: the current folder; swarm: a git worktree and branch per agent) or vg (the draft of a leased Virtual Git task)"},
	{Path: "vg", Type: "object", Default: "", Where: InBoth,
		Doc: "the vg workspace"},
	{Path: "vg.run", Type: "string|array", Default: "none", Where: InBoth,
		Doc: "wrapper command put before vg, which supplies its environment and token, e.g. [\"vg-pult\", \"run\"]"},
	{Path: "vg.bin", Type: "string", Default: `"vg"`, Where: InBoth,
		Doc: "the vg command"},
	{Path: "vg.addr", Type: "string", Default: "", Where: InBoth,
		Doc: "task address used when a task names none"},
	{Path: "vg.goal", Type: "string", Default: "", Where: InBoth,
		Doc: "project/goal: take any ready task of the goal when neither the task nor vg.addr names one"},
	{Path: "vg.lease", Type: "number", Default: "1800", Where: InBoth,
		Doc: "lease of a task in seconds"},
	{Path: "vg.timeout_s", Type: "number", Default: "540", Where: InBoth,
		Doc: "seconds to wait for a task to become ready"},
	{Path: "vg.drafts", Type: "string", Default: "from the wrapper: $PW_WORK, else $VG_SCRATCH_DIR/work, else ~/vg-work", Where: InBoth,
		Doc: "folder holding the drafts, as the wrapper's environment sees it"},
	{Path: "vg.session_env", Type: "string", Default: "", Where: InBoth,
		Doc: "variable the wrapper tells agents apart by; every call of one task carries the same value in it"},
	{Path: "vg.max_resubmits", Type: "number", Default: "3", Where: InBoth,
		Doc: "resubmissions after failed checks; 0 or less: none"},
	{Path: "swarm", Type: "object", Default: "", Where: InSettings,
		Doc: "freehand swarm"},
	{Path: "swarm.max_parallel", Type: "number", Default: "16", Where: InSettings,
		Doc: "agents running at once when -j is not given (1-16)"},

	// Web server and the page.
	{Path: "max_body_mb", Type: "number", Default: "64", Where: InSettings,
		Doc: "largest request body the web server accepts, in MB"},
	{Path: "max_subscribers", Type: "number", Default: "32", Where: InSettings,
		Doc: "event streams open at once on one session"},
	{Path: "max_parallel_turns", Type: "number", Default: "16", Where: InSettings,
		Doc: "turns running at once across sessions"},
	{Path: "parallel_turns_full", Type: "string", Default: `"wait"`, Where: InSettings,
		Doc: "wait or refuse: what a turn does when max_parallel_turns are running"},
	{Path: "max_queued_messages", Type: "number", Default: "64", Where: InSettings,
		Doc: "messages queued on one session"},
	{Path: "session_idle_close_min", Type: "number", Default: "30", Where: InSettings,
		Doc: "minutes after which an idle session without subscribers is closed in the server; 0 never"},
	{Path: "gc_threshold_mb", Type: "number", Default: "2048", Where: InSettings,
		Doc: "trash, traces, command output and old logs the server lets pile up before cleaning; 0 turns it off"},
	{Path: "log_level", Type: "string", Default: `"info"`, Where: InSettings,
		Doc: "level of the web server's journal: debug, info, warn or error"},
	{Path: "web_theme", Type: "string", Default: `"dark"`, Where: InSettings,
		Doc: "system, light or dark"},
	{Path: "show_thinking", Type: "string", Default: `"full"`, Where: InSettings,
		Doc: "titles, full or off: how reasoning summaries are shown in the page"},
	{Path: "notify", Type: "string", Default: "", Where: InSettings,
		Doc: "bell, system or off: how the page tells that a turn ended"},
	{Path: "session_titles", Type: "string", Default: "on", Where: InSettings,
		Doc: "off stops asking the model for a session title"},
	{Path: "web_projects", Type: "object", Default: "", Where: InSettings, Open: true,
		Doc: "folders added to and hidden from the page's sidebar"},

	{Path: "_doc", Type: "object", Default: "", Where: InSession, Open: true,
		Doc: "descriptions of the keys, written to new session configs; not read"},
}

// LookupKey returns the known key at path (dotted).
func LookupKey(path string) (Key, bool) {
	for _, k := range Keys {
		if k.Path == path {
			return k, true
		}
	}
	return Key{}, false
}

// UnknownKey is a key of a config document the program does not know.
type UnknownKey struct {
	// Path is the key, dotted.
	Path string
	// Suggest is the closest known key, or "".
	Suggest string
	// Dotted is set when Path is one top-level key holding a dot that
	// names a known nested key ("vg.run" instead of "vg": {"run": ...}).
	Dotted bool
}

func (u UnknownKey) String() string {
	switch {
	case u.Dotted:
		parts := strings.SplitN(u.Path, ".", 2)
		return fmt.Sprintf("unknown key %q: a dot does not nest; write \"%s\": {\"%s\": ...}", u.Path, parts[0], parts[1])
	case u.Suggest != "":
		return fmt.Sprintf("unknown key %q (did you mean %q?)", u.Path, u.Suggest)
	}
	return fmt.Sprintf("unknown key %q", u.Path)
}

// UnknownKeys lists the keys of d the program does not know: top-level
// keys, and the fields of known objects whose fields are known too. Fields
// of open objects are never listed.
func UnknownKeys(d *Doc) []UnknownKey {
	var out []UnknownKey
	var walk func(prefix string, r gjson.Result)
	walk = func(prefix string, r gjson.Result) {
		r.ForEach(func(k, v gjson.Result) bool {
			path := k.String()
			if prefix != "" {
				path = prefix + "." + path
			}
			// No known key has a dot in its name: "vg.addr" at the top is
			// not the field addr of vg.
			key, ok := LookupKey(path)
			if strings.Contains(k.String(), ".") {
				ok = false
			}
			if !ok {
				out = append(out, unknown(prefix, path))
				return true
			}
			if v.IsObject() && !key.Open && hasChildren(path) {
				walk(path, v)
			}
			return true
		})
	}
	walk("", gjson.ParseBytes(d.Bytes()))
	return out
}

func hasChildren(path string) bool {
	for _, k := range Keys {
		if strings.HasPrefix(k.Path, path+".") {
			return true
		}
	}
	return false
}

func unknown(prefix, path string) UnknownKey {
	u := UnknownKey{Path: path}
	if prefix == "" && strings.Contains(path, ".") {
		if _, ok := LookupKey(path); ok {
			u.Dotted = true
			return u
		}
	}
	best := 3
	for _, k := range Keys {
		if dist := editDistance(path, k.Path); dist < best {
			best, u.Suggest = dist, k.Path
		}
	}
	if u.Suggest == "" && prefix == "" {
		// A nested key written at the top: "worktree_root" for wsl.worktree_root.
		var nested []string
		for _, k := range Keys {
			if i := strings.LastIndexByte(k.Path, '.'); i >= 0 && k.Path[i+1:] == path {
				nested = append(nested, k.Path)
			}
		}
		if len(nested) == 1 {
			u.Suggest = nested[0]
		}
	}
	return u
}

// editDistance is the Levenshtein distance of a and b.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}

// KeyPaths are the paths of all known keys, sorted.
func KeyPaths() []string {
	out := make([]string, 0, len(Keys))
	for _, k := range Keys {
		out = append(out, k.Path)
	}
	sort.Strings(out)
	return out
}
