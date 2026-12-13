# Freehand

Freehand is an agent harness that leaves the decisions to the model. It gives a
language model a shell in your project folder and runs the loop: the model reads
and changes files with commands, Freehand runs them, keeps the transcript and
shows what happened. You use it from a terminal (`freehand`), from a browser
(`freehand web`) or as a desktop app, and you can run several agents at once on
one repository (`freehand swarm`).

What it keeps for you:

- every session on disk (transcript, config, logs), so you can continue, fork or
  export it later;
- checkpoints of your files before each message, so `/undo` and `/rewind` put
  them back;
- a choice of where commands run: on your machine, or in a sandbox inside a WSL2
  distribution on Windows;
- a choice of workspace for headless and parallel runs: git worktrees, or Virtual
  Git drafts leased through `vg`.

Freehand talks to the OpenAI Responses API (with an API key or your ChatGPT
plan), the Anthropic Messages API, any OpenAI-compatible Chat Completions
service, GitHub Copilot, and LLM gateways in front of several of them.

## Building and installing

You need Go 1.27.4 or newer and Git. On Windows, Git for Windows provides the
bash that commands run in by default; PowerShell works too.

```sh
git clone <repository> freehand
cd freehand
go build -o freehand ./cmd/freehand        # on Windows: -o freehand.exe
```

Or install it into `$GOBIN` (by default `~/go/bin`):

```sh
go install ./cmd/freehand
```

`make build` builds every program into `dist/` and, next to them, the Linux
binary `dist/freehand-linux` that the WSL sandbox runs (see
[Executors](#executors)). `make release` builds `freehand` for Linux, macOS and
Windows (amd64 and arm64) into `dist/release` with a `SHA256SUMS` file;
it publishes nothing. For a `v*` tag the desktop-release workflow builds the
same files the same way and attaches them and `SHA256SUMS` to the tag's
GitHub release, next to the desktop packages; `freehand update` downloads from
there once the release is published.

The desktop app is a Wails v2 program. With the `wails` command installed:

```sh
cd cmd/freehand-desktop
wails build                                 # writes build/bin/Freehand(.exe)
```

Everything Freehand stores lives in `~/.freehand` (on Windows
`%USERPROFILE%\.freehand`); set `FREEHAND_HOME` to use another folder.

## First run

1. Sign in, or give it a key:

   ```sh
   freehand login                 # ChatGPT sign-in in the browser (your ChatGPT plan)
   freehand login openai          # or save an OpenAI API key
   freehand login anthropic       # or an Anthropic API key
   ```

   A key in the environment works without `login`: `OPENAI_API_KEY`,
   `ANTHROPIC_API_KEY`, or the variable that `api_key_env` names.
   `freehand login --help` lists the other services (OpenRouter, Gemini,
   DeepSeek, Bedrock, Azure, Vertex AI and more); `--default` makes the service
   the provider of new sessions.

2. Check the setup. `freehand doctor` makes no API calls; it reports git, the
   shells, the executor, the workspace, credentials, unknown config keys, proxy
   settings and disk use:

   ```sh
   freehand doctor
   freehand status                # the sign-in and which API keys are there
   ```

3. Start working in your project folder:

   ```sh
   cd my-project
   freehand                                   # interactive session
   freehand "fix the failing test"            # the same, with a first message
   freehand -p "fix the failing test"         # headless: activity on stderr, the summary on stdout
   ```

The first interactive session in a folder asks whether you trust it: a trusted
folder's `AGENTS.md` and project skills are loaded into the session. The answer
is kept in the `projects` key of your settings. A headless run in a folder you
have not trusted leaves them out and says so.

## Command line

```
freehand [-h] [--version] [-p TASK] [--json] [-c] [--resume [SESSION]] [--fork]
         [--model SESSION_MODEL] [--effort {none,low,medium,high,xhigh,max}]
         [--provider {openai-responses,openai-chat,anthropic,copilot}]
         [--api-base API_BASE] [--api-key-env API_KEY_ENV] [--workspace {worktree,vg}]
         [COMMAND | MESSAGE]
```

| Option | Meaning |
|---|---|
| `-p TASK`, `--print TASK` | run TASK without the interactive UI; activity goes to stderr, the final summary to stdout. `-p -` reads TASK from standard input |
| `--json` | with `-p`: one JSON event per line on stdout (`session`, `model_call`, `text`, `tool_start`, `tool_end`, ..., then `result`) |
| `-c`, `--continue` | continue the most recent session in this folder (with `-p`, TASK is its next message) |
| `--resume [SESSION]` | resume a session by ID or unique prefix; without an ID, pick one from this folder |
| `--fork`, `--fork-session` | with `--resume` or `-c` in an interactive session: go on in a copy, leaving the session as it was |
| `--model SESSION_MODEL` | model for this session |
| `--effort LEVEL` | reasoning effort for this session, among those the model takes (`none`: thinking off) |
| `--provider NAME` | the model API: `openai-responses` (default), `anthropic`, `openai-chat` (needs `--api-base` and `--model`), `copilot` |
| `--api-base URL` | API base URL, e.g. `https://openrouter.ai/api/v1` for `--provider openai-chat` |
| `--api-key-env NAME` | environment variable that holds the API key |
| `--workspace worktree\|vg` | with `-p`: `worktree` (work in the current folder, the default) or `vg` (lease the Virtual Git task `vg.addr`, work in its draft and hand it in); default: the config key `workspace` |
| `--version` | print the version |

A first word that is not a command is the session's first message:
`freehand "add a test for parse"` is an interactive session that starts with it.
Every command takes `-h`/`--help`; `freehand mcp --help` describes the `mcp`
subcommands.

### Commands

| Command | What it does |
|---|---|
| `freehand login [SERVICE]` | sign in with ChatGPT (the default; `--no-browser` prints the link, `--port` sets the callback port, `--new-account` adds another account), or save an API key for a service (`--key-env NAME` saves it under another variable name; `--region`, `--resource`, `--deployment`, `--project` for regional and cloud services; `--default` makes it the provider of new sessions) |
| `freehand logout [SERVICE]` | revoke and remove the ChatGPT sign-in, or remove a saved key (`--key-env NAME`) |
| `freehand status` | the sign-in, the saved and environment API keys, the provider of new sessions |
| `freehand models` | the models you can use (`--provider` to ask another provider); `--sync` refreshes context windows and prices in `models.json` from the model catalog (`--catalog-url` or the key `model_catalog_url`) |
| `freehand sessions [list\|export\|rm] [ID]` | list the sessions of this folder (`--all`: every folder; `--limit N`), export one as Markdown, or with `--html` as a self-contained web page (`-o FILE` writes a file; a name ending in `.html` or `.htm` chooses the web page), delete one (`-y`: do not ask) |
| `freehand trace [ID]` | what each model call of a session (default: the latest one in this folder) was sent and got back, from its call trace: one row per request with its turn, items, new items and outcome, and the context edits between them; `--request N` prints request N exactly as it was sent (indented JSON; `-o FILE` writes it to a file and says if it does not match the recorded hash); `--verify` rebuilds every request and checks it against its hash (exit 1 if one does not match) |
| `freehand skills` | the skills a session started here is told about (name, description, file); with none, the folders they are looked for in. In a folder you have not trusted the project's own skills are left out, and it says so |
| `freehand mcp list\|add\|remove\|tools\|call` | your MCP servers: `add NAME -- COMMAND [ARGS...]` or `add NAME --url URL`, `remove NAME`, `tools NAME [TOOL]` lists a server's tools or shows one, `call NAME TOOL '{"key": "value"}'` calls one (`-` reads the JSON from stdin) |
| `freehand acp` | an ACP v1 agent over stdio, for editors and other clients |
| `freehand web` | the interface in a browser (see [Web interface](#web-interface-and-desktop-app)) |
| `freehand stats` | token use in the last `--days N` days (default 7), one row per tool — Freehand, and for comparison Codex and Claude Code — or with `--by-model` one per tool and model: sessions, model calls, input, cached share, output and cost. Freehand rows show the cost each session recorded; Codex (`~/.codex/sessions/**/rollout-*.jsonl`) and Claude Code (`~/.claude/projects/*/*.jsonl`) are read from their local logs, one session per file, and costed at the price table (with the prices in models.json). Log files last changed before the period are not opened; unreadable files and lines are skipped. A model with no known price adds `+ unpriced` |
| `freehand doctor` | offline environment and security self-check |
| `freehand gc` | reclaim disk space under the home folder (old trash, orphan traces, snapshots); `--days N` (default 30), `--dry-run` |
| `freehand update` | looks up the latest stable release of `one-vs/FreeHand` on GitHub; if it is newer than this program, downloads its `freehand-<os>-<arch>` (`.exe` on Windows), checks it against the release's `SHA256SUMS` and puts it in place of the running program (on Windows the old file is kept as `freehand.exe.old` until the next update). Nothing is replaced when the release has no file for this system, the checksum does not match or the download fails (exit 1) |
| `freehand check [SERVICE]` | a live check of the provider of new sessions, a service preset (`gemini`, `deepseek`, ...) or the ChatGPT sign-in: lists the models, then runs a tiny agent task in a temporary folder (the model is asked to run one bash command and reply with its output) and prints a ✓ or ✗ line each for the model list, the run, streaming, the bash call and the second request after the tool result, then the tokens used. `--provider`, `--api-base`, `--api-key-env`, `--model` and `--effort` (default `low`) choose what is checked. It sends a few small requests to the service; no session is kept. Exit 0 when every check passed, 1 otherwise |
| `freehand swarm` | several agents in parallel on one repository (see [Swarm](#swarm)) |

Exit status: 0 on success, 1 when a run fails, 2 for a usage error or a
settings file that cannot be used, 130 when a run is interrupted.

### In an interactive session

Type `/help` for the commands and keys. The commands:

| Group | Commands |
|---|---|
| Conversation | `/diff` (changes since your last message; `/diff all`, `/diff PATH`), `/undo`, `/rewind [N]`, `/copy [N]`, `/fork` (`/branch`), `/context` (edit the transcript in `$EDITOR`), `/export [FILE]` |
| Session | `/new` (`/clear`), `/resume [ID]`, `/rename`, `/status`, `/quit` (`/exit`, Ctrl-D) |
| Model | `/model`, `/effort`, `/usage` |
| Setup | `/login`, `/logout`, `/mcp`, `/skills`, `/thinking`, `/theme`, `/vim`, `/mouse`, `/help` |

## Web interface and desktop app

```sh
freehand web                    # opens the browser
freehand web --no-open          # prints the address instead
freehand web --port 8080        # a fixed port on 127.0.0.1
freehand web --json             # the address as one JSON line, opens nothing
```

The server listens on 127.0.0.1 only and answers only requests that carry its
token: the address it prints ends in `?token=...`, and API clients send
`Authorization: Bearer <token>`. Ctrl-C stops it. The page shows the sessions of
your folders, a chat per session, the files and git state of the folder, a
terminal, the settings (connections, models, MCP servers, theme) and service
health. `--background` is what the desktop app uses: it reuses the server
already running in the background, or starts one that outlives the app, and
prints its address as one JSON line; its log goes to `web.log` in the home
folder.

The desktop app (`Freehand.exe`, `Freehand.app`, or the Linux binary built by
`wails build`) is the same interface in a window of its own, with the server
running in the same process. It adds system notifications, keyboard shortcuts
and update checks.

## Configuration

Freehand reads two kinds of `config.json`:

- **Your settings**: `~/.freehand/config.json` (`$FREEHAND_HOME/config.json`).
  `freehand login`, `freehand mcp` and the web settings write it too.
- **A session's config**: `~/.freehand/sessions/<id>/config.json`. A new session
  gets the built-in defaults, the settings marked *settings, session* in the
  table below, and the command line's options. Freehand reads it when the
  session starts or is resumed; edit it between runs.

Nested keys are objects: the key `vg.run` is written

```json
{
  "workspace": "vg",
  "vg": {"run": ["vg-pult", "run"], "goal": "project/goal"}
}
```

A key with a dot in its name (`"vg.run": ...`) is not the same thing; Freehand
warns about it.

**Unknown keys.** When a command starts, every key of your settings that
Freehand does not know is reported once on stderr, with the closest known key
when there is one:

```
freehand: /home/me/.freehand/config.json: unknown key "executer" (did you mean "executor"?)
```

`freehand doctor` lists them as `! config keys` rows instead. Fields of
free-form objects (MCP servers, folders, connection profiles, per-model options)
are not checked.

A settings file that is not a JSON object stops every command except `web` with
exit status 2 and says why; fix it or move it away to start from the defaults.

### All keys

*Set in*: **settings** — your `config.json`; **session** — a session's
`config.json`; **settings, session** — your `config.json` for new sessions, and a
session's `config.json` for that session.

<!-- keys:begin (generated from internal/config/keys.go: go test ./internal/config -run Readme -update-readme) -->
| Key | Type | Default | Set in | Description |
|---|---|---|---|---|
| `provider` | string | "openai-responses" | settings, session | API of the model: openai-responses, anthropic, openai-chat or copilot; also the native format of transcript.json |
| `model` | string | the provider's default model | settings, session | model name sent to the API |
| `api_base` | string | the provider's base URL | settings, session | base URL of the API including the version, for example https://api.openai.com/v1 |
| `api_key_env` | string | the provider's variable, e.g. OPENAI_API_KEY | settings, session | environment variable holding the API key; unset means no key (for example behind a proxy) |
| `auth` | string | "auto" | settings, session | auto, chatgpt, api_key, google or none: auto uses the ChatGPT sign-in (`freehand login`) when there is one, else the API key, else no Authorization header |
| `reasoning_effort` | string | "high" | settings, session | reasoning effort of every model call (low, medium, high, or a level the model offers) |
| `reasoning_summary` | string or null | null; "auto" in interactive sessions | session | auto, concise or detailed: ask for reasoning summaries to show; null asks for none |
| `service_tier` | string or null | null | settings, session | openai-responses: processing tier sent unchanged, e.g. priority; null omits the field |
| `context_window` | number or null | the model's known window | settings, session | the model's context window in tokens, for the status line and compaction |
| `max_output_tokens` | number or null | null | settings, session | cap on output tokens per model call; null means no cap |
| `request_extra` | object or null | null | settings, session | openai-chat: extra request fields for the service, e.g. {"reasoning": {"effort": "high"}} (free-form fields) |
| `send_reasoning` | string or bool | "auto" | session | openai-chat: auto, true or false: send earlier reasoning back where the model expects it |
| `stream` | bool | true | session | stream responses as server-sent events; always on with a ChatGPT sign-in |
| `prompt_cache_key` | bool | true | session | send the session ID as prompt_cache_key so every turn of a session reaches the same prompt cache |
| `parallel_tool_calls` | bool | true | session | let the model emit several tool calls in one turn (they run in order) |
| `keep_reasoning_items` | bool | true | session | keep encrypted reasoning items in the transcript for continuity of reasoning across turns |
| `accounts` | object or null | null | session | gateway prefix to account, e.g. {"gw-": "team-a"} requests gw-gpt-x as gw/gpt-x@team-a (free-form fields) |
| `mid_turn_steering` | bool or string | on for steerable models at api.openai.com | session | openai-responses: true/"on" or false/"off": deliver messages typed during a turn over a WebSocket |
| `lora_adapter` | string | — | session | openai-chat with a local inference engine: LoRA adapter to request |
| `kv_retry_max` | number | 3 | session | openai-chat with a local inference engine: retries of an HTTP 507 (KV cache exhausted), 0-100 |
| `model_options` | object | — | settings, session | per-model settings applied when switching to that model: {"<model>": {"reasoning_effort": ..., "context_window": ...}} (free-form fields) |
| `model_defaults` | object | written when a session is created | session | the connection's values that a model switch returns to when model_options has none for the new model (free-form fields) |
| `model_catalog_url` | string | "https://models.dev/api.json" | settings | catalog that `freehand models --sync` reads context windows, limits and prices from |
| `gateway` | object or null | null | settings, session | an LLM gateway in front of several providers; Claude models go to the Messages API, Gemini to Chat Completions, the rest to the Responses API |
| `gateway.api_base` | string | — | settings, session | base URL of the gateway; the gateway is used only when this is set |
| `gateway.api_key_env` | string | — | settings, session | environment variable holding the gateway's key |
| `gateway.anthropic_api_base` | string | api_base without /v1 | settings, session | base URL for Claude models behind the gateway |
| `gateway.accounts` | object | — | settings, session | gateway prefix to account, as the key accounts (free-form fields) |
| `connections` | object | — | settings | saved connection profiles by ID (name, config, models), managed by the web settings (free-form fields) |
| `active_connection` | string | "current" | settings | ID of the connection profile new sessions use |
| `connection_id` | string | written when a session is created | session | the connection profile the session was started with |
| `request_max_retries` | number | 4 | settings, session | HTTP request retries, 0-100 |
| `stream_max_retries` | number | 5 | settings, session | stream reconnection retries per transport, 0-100 |
| `stream_idle_timeout_ms` | number | 300000 | settings, session | milliseconds without response data before reconnecting |
| `unbounded_connection_retries` | bool | true | settings, session | keep waiting for a lost network until cancelled |
| `retry_budget_s` | number or null | null | settings, session | cap on the accumulated retry waits of one model call, in seconds; null uses the retry counts |
| `max_turns` | number or null | 1000; null in interactive sessions | session | maximum loop iterations per run or message; null means unlimited |
| `max_cost_usd` | number or null | null | session | stop when the accumulated cost exceeds this many US dollars; null means unlimited |
| `pricing_per_token` | object or null | the model's built-in price | session | USD per token for the cost shown; null uses the built-in price of the model, or shows no cost for an unknown model |
| `pricing_per_token.input` | number | — | session | price of an input token |
| `pricing_per_token.cached_input` | number | — | session | price of a cached input token |
| `pricing_per_token.output` | number | — | session | price of an output token |
| `pricing_per_token.cache_write` | number | the input price | session | price of writing a token to the prompt cache |
| `pricing_per_token.long_above` | number | — | session | input tokens above which the long prices apply |
| `pricing_per_token.long` | object | — | session | prices for long requests, with the same fields as pricing_per_token |
| `pricing_per_token.long.input` | number | — | session | price of an input token in a long request |
| `pricing_per_token.long.cached_input` | number | — | session | price of a cached input token in a long request |
| `pricing_per_token.long.output` | number | — | session | price of an output token in a long request |
| `pricing_per_token.long.cache_write` | number | — | session | price of a cache write in a long request |
| `status_line` | bool | true | session | print a one-line status (turn, context, tokens, cost, time) after every turn |
| `progress_updates` | bool | false; true in interactive sessions | settings, session | progress instructions to the model and bounded silence reminders |
| `next_question` | bool | false | settings, session | after a turn, suggest the next message in the web page |
| `profile` | string | "cloud" | session | agent profile: cloud, or local-engine for a small local model (append-only transcript, checkpoints, output filter) |
| `output_filter` | object | the profile's filter | session | filter of long bash output, over the profile's defaults; any field set turns it on |
| `output_filter.patterns` | array | — | session | regular expressions marking error lines |
| `output_filter.low_patterns` | array | — | session | regular expressions marking lines kept after the error lines |
| `output_filter.ignore` | array | — | session | regular expressions of spans removed before matching |
| `output_filter.context` | number | — | session | lines kept before and after a marked line |
| `output_filter.max_chars` | number | — | session | characters above which the output is cut by priority |
| `output_filter.max_lines` | number | — | session | lines above which the output is cut by priority |
| `output_filter.max_bytes` | number | — | session | bytes above which the output is cut by priority |
| `output_filter.priority_share` | number | — | session | largest share of each limit given to marked lines and their context |
| `output_filter.command` | string or array | — | session | external filter command reading the output on stdin and writing the kept text |
| `output_filter.timeout` | number | — | session | seconds the external filter may run |
| `compaction` | object | off | settings, session | opt-in summary of older context when the context grows large |
| `compaction.enabled` | bool | false | settings, session | turn compaction on |
| `compaction.threshold_tokens` | number or null | context_window minus reserve_tokens | settings, session | context size that starts a compaction |
| `compaction.reserve_tokens` | number | 16384 | settings, session | tokens kept free below the context window |
| `compaction.keep_recent_tokens` | number | 20000 | settings, session | most recent tokens kept verbatim |
| `compaction.model_overrides` | object | — | settings, session | per "provider/model" overrides of the compaction fields (free-form fields) |
| `workdir` | string | the folder the session was started in | session | working directory of bash and the base of relative paths |
| `shell` | string | "auto" | session | shell of the bash tool: auto, bash, pwsh or powershell |
| `bash_timeout_s` | number | 120 | settings, session | seconds before a command is killed, unless the call gives its own timeout |
| `tool_output_max_chars` | number | 40000 | session | a longer tool result is cut in the middle in the transcript; the full text is kept under log/outputs/ |
| `image_max_bytes` | number | 4000000 | session | the largest image, in bytes, a message from the web page may carry |
| `shell_environment_policy` | object or null | null (all variables) | settings, session | which environment variables commands get |
| `shell_environment_policy.inherit` | string | "all" | settings, session | all, core or none: the variables to start from |
| `shell_environment_policy.ignore_default_excludes` | bool | true | settings, session | false drops variables named like *KEY*, *SECRET* or *TOKEN* |
| `shell_environment_policy.exclude` | array | — | settings, session | glob patterns of variable names to drop |
| `shell_environment_policy.include_only` | array | — | settings, session | glob patterns: when set, only matching variables are kept |
| `shell_environment_policy.set` | object | — | settings, session | variables to add or override; null values are ignored |
| `hooks` | object | — | settings | commands run on events; each event takes a command, {"command", "timeout_s"} or a list of them |
| `hooks.pre_bash` | string or object or array | — | settings | before each command; a hook that fails blocks the command, and its stderr (else stdout) is the reason given to the model |
| `hooks.post_bash` | string or object or array | — | settings | after each command |
| `hooks.post_turn` | string or object or array | — | settings | after each turn |
| `hooks.on_session_start` | string or object or array | — | settings | when a session starts |
| `mcp_servers` | object | — | settings | MCP servers by name: {"command", "args", "env", "cwd", "persistent"} or {"url", "headers"} (free-form fields) |
| `projects` | object | — | settings | folder to "trusted" or "untrusted": whether the folder's instruction files and skills are used (free-form fields) |
| `project_instructions` | bool | whether the folder is trusted | session | read the project's instruction files into the prompt |
| `project_scripts` | object | — | settings | folder to the person's own commands shown for it in the web page (free-form fields) |
| `executor` | string | "local" | settings, session | where commands run: local, or wsl (a sandbox in a WSL2 distribution, Windows); config.json sets it for swarm agents and the vg workspace, a session's config.json for that session |
| `wsl` | object | — | settings, session | the wsl executor; set where executor is set |
| `wsl.distro` | string | the default distribution | settings, session | WSL distribution the commands run in |
| `wsl.network` | string | "host" | settings, session | host, or none for commands without network |
| `wsl.sandbox` | bool | true | settings, session | false runs commands with plain bash, the whole distribution visible (debugging only) |
| `wsl.max_parallel` | number | 16 | settings, session | commands running at once in the distribution |
| `wsl.worktree_root` | bool or string | unset (next to the repository) | settings | with executor wsl: put swarm worktrees in the distribution's file system; true is ~/.freehand/worktrees, a string a Linux path |
| `workspace` | string | "worktree" | settings, session | workspace of -p and swarm: worktree (-p: the current folder; swarm: a git worktree and branch per agent) or vg (the draft of a leased Virtual Git task) |
| `vg` | object | — | settings, session | the vg workspace |
| `vg.run` | string or array | none | settings, session | wrapper command put before vg, which supplies its environment and token, e.g. ["vg-pult", "run"] |
| `vg.bin` | string | "vg" | settings, session | the vg command |
| `vg.addr` | string | — | settings, session | task address used when a task names none |
| `vg.goal` | string | — | settings, session | project/goal: take any ready task of the goal when neither the task nor vg.addr names one |
| `vg.lease` | number | 1800 | settings, session | lease of a task in seconds |
| `vg.timeout_s` | number | 540 | settings, session | seconds to wait for a task to become ready |
| `vg.drafts` | string | from the wrapper: $PW_WORK, else $VG_SCRATCH_DIR/work, else ~/vg-work | settings, session | folder holding the drafts, as the wrapper's environment sees it |
| `vg.session_env` | string | — | settings, session | variable the wrapper tells agents apart by; every call of one task carries the same value in it |
| `vg.max_resubmits` | number | 3 | settings, session | resubmissions after failed checks; 0 or less: none |
| `swarm` | object | — | settings | freehand swarm |
| `swarm.max_parallel` | number | 16 | settings | agents running at once when -j is not given (1-16) |
| `max_body_mb` | number | 64 | settings | largest request body the web server accepts, in MB |
| `max_subscribers` | number | 32 | settings | event streams open at once on one session |
| `max_parallel_turns` | number | 16 | settings | turns running at once across sessions |
| `parallel_turns_full` | string | "wait" | settings | wait or refuse: what a turn does when max_parallel_turns are running |
| `max_queued_messages` | number | 64 | settings | messages queued on one session |
| `session_idle_close_min` | number | 30 | settings | minutes after which an idle session without subscribers is closed in the server; 0 never |
| `gc_threshold_mb` | number | 2048 | settings | trash, traces, command output and old logs the server lets pile up before cleaning; 0 turns it off |
| `log_level` | string | "info" | settings | level of the web server's journal: debug, info, warn or error |
| `web_theme` | string | "dark" | settings | system, light or dark |
| `show_thinking` | string | "full" | settings | titles, full or off: how reasoning summaries are shown in the page |
| `notify` | string | — | settings | bell, system or off: how the page tells that a turn ended |
| `session_titles` | string | on | settings | off stops asking the model for a session title |
| `web_projects` | object | — | settings | folders added to and hidden from the page's sidebar (free-form fields) |
| `_doc` | object | — | session | descriptions of the keys, written to new session configs; not read (free-form fields) |
<!-- keys:end -->

## Executors

The executor decides where the model's commands run. Set `executor` in a
session's `config.json`, or in your settings for swarm agents and the vg
workspace. `freehand doctor` shows which one a new session gets and checks it.

**`local`** (the default): commands run on your machine in the shell that
`shell` names: `auto` picks bash (on Windows the bash of Git for Windows) and
falls back to PowerShell; `bash`, `pwsh` and `powershell` choose one.
`shell_environment_policy` filters the environment they get, and
`bash_timeout_s` bounds each command unless the model gives its own timeout.

**`wsl`** (Windows): commands run in a WSL2 distribution inside a bubblewrap
sandbox that sees only the session's folder. You need:

- WSL2 with a distribution (`wsl.distro`, default: the default distribution);
- bubblewrap in it: `sudo apt install bubblewrap`;
- the Linux build of Freehand, which runs as the sandbox host: `freehand-linux`
  next to `freehand.exe` (`make build` puts it there), or its path in
  `FREEHAND_SANDBOX_HOST`.

`wsl.network: "none"` takes the network away from the commands;
`wsl.max_parallel` bounds the commands running at once in the distribution
(default 16); `wsl.sandbox: false` runs plain bash with the whole distribution
visible, for debugging only. One sandbox host serves every session that uses a
distribution.

With `"executor": "wsl"`, `wsl.worktree_root` puts the worktrees of `freehand
swarm` in the distribution's own file system, which is much faster for many
small files than `/mnt/c`: `true` uses `~/.freehand/worktrees`, a string names
another Linux folder.

## Workspaces

The workspace decides what a headless run (`-p`) and each swarm agent works in.
Choose it with `--workspace` or the key `workspace`.

### `worktree` (default)

`freehand -p` works in the current folder. `freehand swarm` gives each agent a
git worktree and a branch of its own (`swarm/<run>/<nn>-<title>`), next to the
repository in `<repo>-swarm/<run>/` (or under `wsl.worktree_root`). Nothing is
merged: review the branches and merge them yourself.

### `vg` (Virtual Git)

The agent leases a Virtual Git task, works in the task's draft and hands it in;
Freehand runs every `vg` call itself, in the order `vg task next` → open the
draft → `vg task submit`. The keys:

| Key | Meaning |
|---|---|
| `vg.run` | the wrapper put before every `vg` call, which supplies vg's environment and token, e.g. `["vg-pult", "run"]` or `"vg-pult run"`; Freehand never reads or passes that environment itself |
| `vg.bin` | the `vg` command (default `vg`) |
| `vg.addr` | the task to lease, `project/goal/task`, when the task itself names none |
| `vg.goal` | `project/goal`: lease any ready task of the goal when neither the task nor `vg.addr` names one |
| `vg.drafts` | folder of the drafts as the wrapper's environment sees it; unset, the wrapper's environment decides: `$PW_WORK`, else `$VG_SCRATCH_DIR/work`, else `~/vg-work` |
| `vg.session_env` | the variable the wrapper tells agents apart by; every call for one task carries the same 12-character value in it, so the lease and the submission come from the same subject |
| `vg.lease`, `vg.timeout_s` | lease length (default 1800 s) and how long to wait for a ready task (default 540 s) |
| `vg.max_resubmits` | how many times a submission whose checks failed goes back to the model with the diagnostics (default 3; 0 or less: none) |

A headless run: `freehand -p "TASK" --workspace vg`. The task statement the
lease carries is what the agent works on. When no task is ready the agent does
not start and the run exits 0; a task held by another worker exits 1. A
submission under a lost lease (`STALE_LEASE`) stops the run. Interactive
sessions, `-c` and `--resume` cannot use the vg workspace.

In a draft the agent is told, and must keep to it: the folder is not a git
repository, git commands fail there, and it does not commit, branch or push; it
edits the files in place and Freehand hands the draft in when it finishes.

On Windows vg and its drafts live in WSL: set `"executor": "wsl"`; `vg` then
runs in the distribution outside the sandbox. `freehand doctor` runs
`vg version` through the wrapper and shows the contract version.

## Swarm

```sh
freehand swarm --plan plan.md --tasks tasks.md [-j N] [--workspace worktree|vg]
```

- `--plan FILE`: the plan every agent shares; it goes into a prompt prefix that
  is byte-identical for all agents, so providers can cache it.
- `--tasks FILE`: one agent per task. Each `## ` heading starts a task (the
  heading is its title, the text below it the task); without headings, each
  top-level `- ` or `* ` item is a task, and indented lines below an item belong
  to it. With `--workspace vg`, a task whose title is an address
  `project/goal/task` leases that task; the others take `vg.addr` or any ready
  task of `vg.goal`.
- `-j N`: agents running at once, 1 to 16 (default: `swarm.max_parallel`, else
  16).

```markdown
## Add a README
Write README.md for the command line.

## Add a licence
Add the MIT licence as LICENSE.
```

Each agent is a headless session with the `local-engine` profile. Progress goes
to stderr; the report on stdout has one line per agent with its status, branch,
worktree and session, then `Nothing was merged; review each branch and merge it
yourself.` The exit status is 0 when every agent is done, 1 otherwise, 130 when
interrupted.

## Sessions and resuming

Each session is a folder `~/.freehand/sessions/<id>` (the ID is the start time
and a random suffix) holding `config.json`, `transcript.json` (what the model
sees; you may edit it, `/context` opens it), `session.json` and `log/`.

```sh
freehand sessions                    # this folder's sessions
freehand sessions --all              # every folder's
freehand -c                          # continue the latest session here
freehand --resume                    # pick one of this folder's sessions
freehand --resume 20261210-1442      # by ID or unique prefix
freehand --resume 20261210-1442 --fork   # go on in a copy
freehand -c -p "now run the tests"   # the next message of the latest session, headless
freehand sessions export 20261210-1442 -o notes.md
freehand sessions rm 20261210-1442
```

A headless run with `-c` or `--resume` goes on in the session itself.
Options that are fixed for a session (such as the provider) are ignored when
resuming, and Freehand says so. Inside a session, `/resume`, `/fork` and `/new`
do the same.

## Limits and health

The web server bounds what it does; the keys go in your settings:
`max_body_mb` (largest request body, default 64), `max_subscribers` (event
streams per session, 32), `max_parallel_turns` (turns running at once, 16;
`parallel_turns_full`: `wait` or `refuse` when they are all busy),
`max_queued_messages` (per session, 64), `session_idle_close_min` (idle sessions
without subscribers are closed after 30 minutes; 0 never) and `gc_threshold_mb`
(automatic clean-up above 2048 MB of trash, traces and output; 0 off).
`log_level` sets the server's JSON journal (`debug`, `info`, `warn`, `error`).

`GET /api/health` reports the version, process ID, uptime, open sessions,
running and waiting turns, subscribers, goroutines, memory (RSS) and handles. It
needs the token like every other request:

```sh
curl -H "Authorization: Bearer <token>" http://127.0.0.1:<port>/api/health
```

```json
{"build":"","closing":false,"goroutines":7,"handles":165,"pid":44964,"rss_bytes":17334272,
 "sessions":0,"sessions_closed_idle":0,"subscribers":0,"turns":0,"turns_max":16,
 "turns_waiting":0,"uptime_s":3.5,"version":"0.1.3"}
```

`freehand gc` frees disk space by hand; `freehand doctor` shows how much the
home folder holds.

## Troubleshooting

- **Start with `freehand doctor`.** It names what is missing and how to fix it.
- **"not configured — run `freehand login` or set an API key"**: sign in, save a
  key, or export the variable `api_key_env` names. `freehand status` shows what
  Freehand sees.
- **A warning about an unknown key** at start: the key is misspelt, written at
  the wrong level (`worktree_root` instead of `wsl.worktree_root`), or written
  with a dot instead of as a nested object. Freehand ignores it until you fix it.
- **"config.json ... is not usable"** and exit status 2: the settings file is not
  a JSON object; fix it or move it away.
- **No shell found**: install Git for Windows (bash) or set `"shell": "pwsh"` or
  `"powershell"` in the session's `config.json`.
- **`wsl: bwrap not found`**: install bubblewrap in the distribution
  (`sudo apt install bubblewrap`). If the sandbox host cannot be found, put
  `freehand-linux` next to `freehand.exe` or set `FREEHAND_SANDBOX_HOST`.
- **Swarm worktrees on `/mnt/c` are slow**: set `"executor": "wsl"` and
  `"wsl": {"worktree_root": true}`.
- **"the vg workspace on Windows runs through WSL"**: set `"executor": "wsl"` in
  your settings.
- **"the task is held by another worker ... the agent did not start"**: someone
  else holds the lease; name another task or wait for it to be free.
- **The web page asks for a token**: open the full address the server printed,
  including `?token=...`; `freehand web --no-open` prints it again.
- **Disk use grows**: `freehand gc --dry-run` shows what can go, `freehand gc`
  removes it; the server also cleans up above `gc_threshold_mb`.
