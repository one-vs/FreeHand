// Command freehand is the Freehand agent harness: an interactive session in the
// current directory, headless runs (-p), and subcommands for sign-in, models,
// sessions and upkeep.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/mcp"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/sandbox"
	"github.com/one-vs/freehand-go/internal/workspace"
)

// Version is the release version.
const Version = agent.Version

var providers = []string{config.ProviderResponses, config.ProviderChat, config.ProviderAnthropic, config.ProviderCopilot}

var workspaceKinds = []string{workspace.KindWorktree, workspace.KindVG}

// app is one run of the command: its streams and working directory.
type app struct {
	stdin     io.Reader
	stdinFile *os.File // when stdin is a file (for terminal checks); nil in tests
	in        *lineReader
	stdout    io.Writer
	stderr    io.Writer
	cwd       string
	// interrupts delivers Ctrl-C; nil when none is watched.
	interrupts <-chan os.Signal
	root       *command
	// vg is the vg workspace of a headless run; nil works in place.
	vg      *vgRun
	vgClose func()
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == sandbox.HostCommand {
		os.Exit(sandbox.ServeHost(os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == proc.GroupCommand {
		os.Exit(proc.Supervise(os.Args[2:]))
	}
	if exe, err := os.Executable(); err == nil && runtime.GOOS != "windows" {
		proc.Supervisor = exe // a command's group dies with this process, even killed (design 2.5a)
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	a := &app{stdin: os.Stdin, stdinFile: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, cwd: cwd, interrupts: sig}
	os.Exit(a.main(os.Args[1:]))
}

func (a *app) terminal() bool { return a.stdinFile != nil && isTerminal(a.stdinFile) }

func (a *app) errorf(format string, v ...any) { fmt.Fprintf(a.stderr, format+"\n", v...) }

func (a *app) printf(format string, v ...any) { fmt.Fprintf(a.stdout, format+"\n", v...) }

// lockedWriter makes each Write whole and safe to call from several goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// locked wraps w in a lockedWriter once; nil stays nil.
func locked(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	if _, ok := w.(*lockedWriter); ok {
		return w
	}
	return &lockedWriter{w: w}
}

// valueOptions take a value; firstMessage skips it.
var valueOptions = map[string]bool{"-p": true, "--print": true, "--model": true, "--effort": true, "--provider": true,
	"--api-base": true, "--api-key-env": true, "--workspace": true}

// firstMessage takes `freehand "fix the failing test"` apart: a first word that is
// not a subcommand is the session's first message.
func firstMessage(argv []string, commands map[string]bool) ([]string, string, bool) {
	for i := 0; i < len(argv); {
		arg := argv[i]
		if arg == "--" {
			return argv, "", false
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if valueOptions[arg] {
				i += 2
			} else {
				i++
			}
			if arg == "--resume" && i < len(argv) && !strings.HasPrefix(argv[i], "-") && !commands[argv[i]] {
				i++
			}
			continue
		}
		if commands[arg] {
			return argv, "", false
		}
		rest := append(append([]string{}, argv[:i]...), argv[i+1:]...)
		return rest, arg, true
	}
	return argv, "", false
}

func (a *app) main(argv []string) int {
	if a.in == nil {
		a.in = newLineReader(a.stdin)
	}
	// Swarm agents report progress from their own goroutines.
	a.stdout, a.stderr = locked(a.stdout), locked(a.stderr)
	root := a.parser()
	a.root = root
	if len(argv) > 0 && argv[0] == "mcp" && !(len(argv) > 1 && (argv[1] == "-h" || argv[1] == "--help")) {
		return mcp.Command(argv[1:], a.stdin, a.stdout, a.stderr)
	}
	for _, x := range argv {
		if x == "--version" {
			a.printf("freehand %s", Version)
			return 0
		}
		if x == "--" {
			break
		}
	}
	commands := map[string]bool{}
	for _, s := range root.subs {
		commands[s.name] = true
	}
	rest, first, hasFirst := firstMessage(argv, commands)
	args, err := root.parse(rest)
	var help *helpRequested
	var ue *usageError
	switch {
	case errors.As(err, &help):
		help.cmd.printHelp(a.stdout)
		return 0
	case errors.As(err, &ue):
		ue.cmd.printUsageError(a.stderr, ue.msg)
		return 2
	case err != nil:
		a.errorf("%v", err)
		return 2
	}
	if hasFirst && args.has("task") {
		root.printUsageError(a.stderr, fmt.Sprintf("give the task once: after -p, or as '%s' without -p", first))
		return 2
	}
	if args.str("command") != "web" {
		if problem := settingsProblem(); problem != "" {
			a.errorf("%s", problem)
			return 2
		}
	}
	// Once per start: doctor lists them in its report, and the web server
	// started in the background was warned of by the command that started it.
	if cmd := args.str("command"); cmd != "doctor" && !(cmd == "web" && args.flag("daemon")) {
		for _, w := range unknownSettings() {
			a.errorf("freehand: %s: %s", config.SettingsPath(), w)
		}
	}
	if args.command != root {
		return args.command.run(args)
	}
	return a.runRoot(args, first)
}

// settingsProblem is why config.json cannot be used; "" when it can.
func settingsProblem() string {
	d, err := config.ReadSettings()
	if err != nil {
		return err.Error()
	}
	if err := agent.ValidateCompaction(d.Get("compaction")); err != nil {
		return config.SettingsPath() + ": " + err.Error()
	}
	return ""
}

// unknownSettings describes each key of config.json the program does not
// know; none when the file cannot be read (settingsProblem says why).
func unknownSettings() []string {
	d, err := config.ReadSettings()
	if err != nil {
		return nil
	}
	var out []string
	for _, u := range config.UnknownKeys(d) {
		out = append(out, u.String())
	}
	return out
}

func notImplemented(a *app, name string) func(*args) int {
	return func(*args) int {
		a.errorf("freehand %s: not implemented yet", name)
		return 2
	}
}

func (a *app) parser() *command {
	root := &command{name: "freehand", subDest: "command", description: "An agent harness that leaves the decisions to " +
		"the model. Run without a command for an interactive session in the current directory."}
	root.add(&option{names: []string{"--version"}, dest: "version", kind: flagBool,
		help: "show program's version number and exit"})
	root.add(&option{names: []string{"-p", "--print"}, dest: "task", kind: flagValue, metavar: "TASK",
		help: "run TASK without the interactive UI; activity goes to stderr, the final summary to stdout. " +
			"`-p -` reads TASK from standard input"})
	root.add(&option{names: []string{"--json"}, dest: "json", kind: flagBool, help: "with -p: print one JSON event per " +
		"line on stdout (text, tool_start, tool_end, context_edit, ..., then result)"})
	root.add(&option{names: []string{"-c", "--continue"}, dest: "cont", kind: flagBool,
		help: "continue the most recent session in this directory (with -p: TASK is its next message)"})
	root.add(&option{names: []string{"--resume"}, dest: "resume", kind: flagOptional, metavar: "SESSION",
		help: "resume a session by ID (prefix), or pick one from this directory"})
	root.add(&option{names: []string{"--fork", "--fork-session"}, dest: "fork", kind: flagBool,
		help: "with --resume or -c: go on in a copy of the session, leaving it as it was"})
	root.add(&option{names: []string{"--model"}, dest: "session_model", kind: flagValue, help: "model for this session"})
	root.add(&option{names: []string{"--effort"}, dest: "session_effort", kind: flagValue,
		choices: []string{"none", "low", "medium", "high", "xhigh", "max"},
		help:    "reasoning effort for this session, among those the model takes (none: thinking off)"})
	root.add(&option{names: []string{"--provider"}, dest: "provider", kind: flagValue, choices: providers,
		help: "the model API: OpenAI Responses (default; ChatGPT sign-in or OPENAI_API_KEY), Anthropic " +
			"(ANTHROPIC_API_KEY), or OpenAI-compatible Chat Completions (--api-base)"})
	root.add(&option{names: []string{"--api-base"}, dest: "api_base", kind: flagValue,
		help: "API base URL, e.g. https://openrouter.ai/api/v1 for --provider openai-chat"})
	root.add(&option{names: []string{"--api-key-env"}, dest: "api_key_env", kind: flagValue,
		help: "environment variable that holds the API key"})
	root.add(&option{names: []string{"--workspace"}, dest: "workspace", kind: flagValue, choices: workspaceKinds,
		help: "with -p: worktree (work in the current directory, the default) or vg (lease the Virtual Git task vg.addr, " +
			"work in its draft and hand it in); default: the config key workspace"})

	keyServices := []string{"chatgpt", "copilot"}
	for _, s := range config.Services {
		keyServices = append(keyServices, s.ID)
	}
	p := root.sub("login", "Continue with ChatGPT (your ChatGPT plan), or save an API key: `login openai`, "+
		"`login anthropic`")
	p.pos = []*positional{{name: "service", optional: true, def: "chatgpt", choices: keyServices,
		help: "chatgpt (the default) signs in through the browser; openai and anthropic ask for an API key; " +
			"vertex and vertex-claude use the Google Cloud sign-in"}}
	p.add(&option{names: []string{"--key-env"}, dest: "key_env", kind: flagValue, metavar: "NAME", help: "save a key " +
		"under this variable's name instead, for a gateway or another service that config.json names with \"api_key_env\""})
	p.add(&option{names: []string{"--default"}, dest: "default", kind: flagBool, help: "make this the provider of new sessions"})
	p.add(&option{names: []string{"--region"}, dest: "region", kind: flagValue,
		help: "the region of a regional service (bedrock: default AWS_REGION or us-east-1)"})
	p.add(&option{names: []string{"--resource"}, dest: "resource", kind: flagValue,
		help: "the resource name in an Azure service's address (azure, azure-claude)"})
	p.add(&option{names: []string{"--deployment"}, dest: "deployment", kind: flagValue,
		help: "the deployment name an Azure service calls the model by"})
	p.add(&option{names: []string{"--project"}, dest: "project", kind: flagValue,
		help: "the Google Cloud project of a Vertex AI service (default GOOGLE_CLOUD_PROJECT)"})
	p.add(&option{names: []string{"--new-account"}, dest: "new_account", kind: flagBool, help: "register another ChatGPT account"})
	p.add(&option{names: []string{"--port"}, dest: "port", kind: flagValue, isInt: true, def: "1455",
		help: "local callback port (default 1455)"})
	p.add(&option{names: []string{"--no-browser"}, dest: "no_browser", kind: flagBool,
		help: "print the sign-in link instead of opening a browser"})
	p.run = a.cmdLogin

	var logoutChoices []string
	for _, s := range keyServices {
		if s != "vertex" && s != "vertex-claude" {
			logoutChoices = append(logoutChoices, s)
		}
	}
	p = root.sub("logout", "revoke and remove the ChatGPT sign-in, or remove a saved API key")
	p.pos = []*positional{{name: "service", optional: true, def: "chatgpt", choices: logoutChoices}}
	p.add(&option{names: []string{"--key-env"}, dest: "key_env", kind: flagValue, metavar: "NAME",
		help: "remove the key saved under this variable's name"})
	p.run = a.cmdLogout

	root.sub("status", "show the sign-in and which API keys are there").run = a.cmdStatus

	p = root.sub("models", "list the models you can use, or sync pricing/context windows")
	p.add(&option{names: []string{"--provider"}, dest: "provider", kind: flagValue, choices: providers,
		help: "default: the provider of new sessions"})
	p.add(&option{names: []string{"--sync"}, dest: "sync", kind: flagBool,
		help: "refresh models.json context windows and pricing from the model catalog (models.dev)"})
	p.add(&option{names: []string{"--catalog-url"}, dest: "catalog_url", kind: flagValue,
		help: "override the catalog JSON URL for --sync"})
	p.run = a.cmdModels

	p = root.sub("sessions", "list, export or delete sessions")
	p.pos = []*positional{{name: "action", optional: true, def: "list", choices: []string{"list", "export", "rm"}},
		{name: "id", optional: true, help: "session ID (a unique prefix is enough)"}}
	p.add(&option{names: []string{"--all"}, dest: "all", kind: flagBool, help: "list sessions from every directory"})
	p.add(&option{names: []string{"--limit"}, dest: "limit", kind: flagValue, isInt: true, def: "30"})
	p.add(&option{names: []string{"-o", "--output"}, dest: "output", kind: flagValue,
		help: "export: write to this file instead of stdout (.html for a web page)"})
	p.add(&option{names: []string{"--html"}, dest: "html", kind: flagBool,
		help: "export: a self-contained web page instead of Markdown"})
	p.add(&option{names: []string{"-y", "--yes"}, dest: "yes", kind: flagBool, help: "rm: do not ask"})
	p.run = a.cmdSessions

	p = root.sub("trace", "what each model call of a session was sent and got back")
	p.pos = []*positional{{name: "id", optional: true, help: "session ID (a unique prefix; default: the latest session here)"}}
	p.add(&option{names: []string{"--request"}, dest: "request", kind: flagValue, isInt: true,
		help: "print request N exactly as it was sent (JSON)"})
	p.add(&option{names: []string{"--verify"}, dest: "verify", kind: flagBool,
		help: "rebuild every request and check it against its hash"})
	p.add(&option{names: []string{"-o", "--output"}, dest: "output", kind: flagValue,
		help: "--request: write to this file instead of stdout"})
	p.run = notImplemented(a, "trace")

	root.sub("skills", "list the skills a session here is told about").run = notImplemented(a, "skills")

	p = root.sub("mcp", "MCP servers: list, add, remove; `tools` and `call` reach one from a command")
	p.subDest = "action"
	p.passThrough = true
	p.run = func(x *args) int { return mcp.Command(x.tail, a.stdin, a.stdout, a.stderr) }
	m := p.sub("list", "the servers in config.json")
	m.run = p.run
	m = p.sub("add", "add a server: `add NAME -- COMMAND [ARGS...]` or `add NAME --url URL`")
	m.pos = []*positional{{name: "server", metavar: "NAME"}, {name: "argv", metavar: "COMMAND", rest: true,
		help: "after `--`: the command that starts the server"}}
	m.add(&option{names: []string{"--url"}, dest: "url", kind: flagValue, help: "a server reached over HTTP"})
	m.add(&option{names: []string{"--header"}, dest: "header", kind: flagAppend, metavar: "NAME=VALUE",
		help: "a header for --url; ${VAR} is taken from the environment at each call"})
	m.add(&option{names: []string{"--env"}, dest: "env", kind: flagAppend, metavar: "NAME=VALUE",
		help: "a variable for the server's process; ${VAR} is taken from the environment at each call"})
	m.add(&option{names: []string{"--persistent"}, dest: "persistent", kind: flagBool,
		help: "keep a stdio server running in the background across calls (idle timeout 5 min)"})
	m.run = p.run
	m = p.sub("remove", "remove a server")
	m.pos = []*positional{{name: "server", metavar: "NAME"}}
	m.run = p.run
	m = p.sub("tools", "a server's tools; with a tool's name, its description and input schema")
	m.pos = []*positional{{name: "server", metavar: "NAME"}, {name: "tool", optional: true}}
	m.add(&option{names: []string{"--json"}, dest: "json", kind: flagBool, help: "every tool with its schema, as JSON"})
	m.add(&option{names: []string{"--timeout"}, dest: "timeout", kind: flagValue, isFloat: true, def: "120",
		help: "seconds to wait for the server (default 120)"})
	m.run = p.run
	m = p.sub("call", "call a tool: `call NAME TOOL '{\"key\": \"value\"}'` (`-` reads the JSON from stdin)")
	m.pos = []*positional{{name: "server", metavar: "NAME"}, {name: "tool"}, {name: "arguments", optional: true, def: "{}"}}
	m.add(&option{names: []string{"--timeout"}, dest: "timeout", kind: flagValue, isFloat: true, def: "120",
		help: "seconds to wait for the server (default 120)"})
	m.run = p.run

	root.sub("acp", "ACP v1 agent over stdio for editors and other clients").run = a.cmdACP

	p = root.sub("web", "the interface in a browser window, served to this machine only")
	p.add(&option{names: []string{"--port"}, dest: "port", kind: flagValue, isInt: true, def: "0",
		help: "port on 127.0.0.1 (default: any free one)"})
	p.add(&option{names: []string{"--no-open"}, dest: "no_open", kind: flagBool,
		help: "print the address instead of opening a browser"})
	p.add(&option{names: []string{"--background"}, dest: "background", kind: flagBool, help: "for the desktop app: use " +
		"the server running in the background, or start one that outlives the app, and print its address as one JSON line"})
	p.add(&option{names: []string{"--daemon"}, dest: "daemon", kind: flagBool, hidden: true})
	p.add(&option{names: []string{"--json"}, dest: "json", kind: flagBool,
		help: "print the address as one JSON line and open nothing (what the desktop app uses)"})
	p.run = a.cmdWeb

	p = root.sub("stats", "token use: Freehand, and Codex and Claude Code from their local logs")
	p.add(&option{names: []string{"--days"}, dest: "days", kind: flagValue, isFloat: true, def: "7",
		help: "period in days (default 7)"})
	p.add(&option{names: []string{"--by-model"}, dest: "by_model", kind: flagBool, help: "one row per tool and model"})
	p.run = notImplemented(a, "stats")

	root.sub("doctor", "offline environment and security self-check (no API calls)").run = a.cmdDoctor

	p = root.sub("gc", "reclaim disk space under ~/.freehand (old trash, orphan traces, snapshots)")
	p.add(&option{names: []string{"--days"}, dest: "days", kind: flagValue, isFloat: true, def: "30",
		help: "clean trash and outputs older than this many days (default 30)"})
	p.add(&option{names: []string{"--dry-run"}, dest: "dry_run", kind: flagBool,
		help: "show what would be removed without deleting anything"})
	p.run = a.cmdGC

	root.sub("update", "upgrade Freehand to the latest release").run = notImplemented(a, "update")

	var checkServices []string
	for _, s := range config.Services {
		if s.ID != "vertex" && s.ID != "vertex-claude" {
			checkServices = append(checkServices, s.ID)
		}
	}
	p = root.sub("check", "live check of a provider or sign-in with a tiny agent run")
	p.pos = []*positional{{name: "service", optional: true, choices: checkServices,
		help: "service preset (e.g. gemini, deepseek)"}}
	p.add(&option{names: []string{"--provider"}, dest: "provider", kind: flagValue, choices: providers})
	p.add(&option{names: []string{"--api-base"}, dest: "api_base", kind: flagValue, help: "API base URL"})
	p.add(&option{names: []string{"--api-key-env"}, dest: "api_key_env", kind: flagValue,
		help: "environment variable holding the API key"})
	p.add(&option{names: []string{"--model"}, dest: "model", kind: flagValue,
		help: "model slug (default: preset model, or gpt-6.1-sol on ChatGPT)"})
	p.add(&option{names: []string{"--effort"}, dest: "effort", kind: flagValue, def: "low",
		choices: []string{"low", "medium", "high"}, help: "reasoning effort (default low)"})
	p.run = notImplemented(a, "check")

	p = root.sub("swarm", "run several agents in parallel on one repository, each in its own worktree")
	p.add(&option{names: []string{"--plan"}, dest: "plan", kind: flagValue, metavar: "FILE", help: "the plan every agent shares"})
	p.add(&option{names: []string{"--tasks"}, dest: "tasks", kind: flagValue, metavar: "FILE", help: "the tasks, one agent each"})
	p.add(&option{names: []string{"-j"}, dest: "jobs", kind: flagValue, isInt: true, metavar: "N",
		help: "agents at a time (default: swarm.max_parallel)"})
	p.add(&option{names: []string{"--workspace"}, dest: "workspace", kind: flagValue, choices: workspaceKinds,
		help: "where each agent works: worktree (a git worktree and branch each, the default) or vg (a Virtual Git draft " +
			"of its task, handed in with vg task submit); default: the config key workspace"})
	p.run = a.cmdSwarm
	return root
}
