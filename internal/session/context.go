package session

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

// ProjectFiles are the instruction files read per directory, the first that exists.
var ProjectFiles = []string{"AGENTS.md", "CLAUDE.md"}

// gitArgs run git without the repository's fsmonitor command: opening a folder
// nobody has looked at yet must not run code from its .git/config.
var gitArgs = []string{"-c", "core.fsmonitor=false"}

// GitRoot is the top of the git repository cwd is in; "" when none.
func GitRoot(cwd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append(gitArgs, "rev-parse", "--show-toplevel")...)
	cmd.Dir = cwd
	out, err := cmd.Output()
	s := strings.TrimSpace(string(out))
	if err != nil || s == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(s))
}

// resolve is a path made absolute with links followed (as far as it exists).
func resolve(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// ProjectKey is what a trust decision is recorded for: the repository a folder
// is in, or the folder itself.
func ProjectKey(cwd string) string {
	c := resolve(cwd)
	if r := GitRoot(c); r != "" {
		return r
	}
	return c
}

// Trust reports whether the person trusts the folder; ok is false when they
// have not said.
func Trust(cwd string) (trusted, ok bool) {
	p := config.LoadSettings().Get("projects")
	if !p.IsObject() {
		return false, false
	}
	switch p.Get(gjson.Escape(ProjectKey(cwd))).String() {
	case "trusted":
		return true, true
	case "untrusted":
		return false, true
	}
	return false, false
}

// SetTrust records whether the person trusts the folder.
func SetTrust(cwd string, trusted bool) error {
	key := ProjectKey(cwd)
	level := "untrusted"
	if trusted {
		level = "trusted"
	}
	return home.WithLock(home.ConfigLockPath(), func() error {
		d, err := config.ReadSettings()
		if err != nil {
			return err
		}
		projects := config.NewDoc()
		if p := d.Get("projects"); p.IsObject() {
			projects, _ = config.ParseDoc([]byte(p.Raw))
		}
		if err := projects.Set(key, level); err != nil {
			return err
		}
		if err := d.SetRaw("projects", projects.Bytes()); err != nil {
			return err
		}
		return config.WriteSettings(d)
	})
}

// FindProjectFiles is AGENTS.md (or CLAUDE.md) from the repository root down to
// cwd, outermost first.
func FindProjectFiles(cwd string) []string {
	c := resolve(cwd)
	root := GitRoot(c)
	if root == "" {
		root = c
	}
	root = resolve(root)
	dirs := []string{c}
	if c != root && within(c, root) {
		for p := filepath.Dir(c); ; p = filepath.Dir(p) {
			dirs = append(dirs, p)
			if p == root || filepath.Dir(p) == p {
				break
			}
		}
	}
	var found []string
	for i := len(dirs) - 1; i >= 0; i-- {
		for _, name := range ProjectFiles {
			f := filepath.Join(dirs[i], name)
			if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
				found = append(found, f)
				break
			}
		}
	}
	return found
}

func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Environment is the <environment> part of the context block.
func Environment(cwd string) string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "sh"
	}
	shell = filepath.Base(filepath.FromSlash(shell))
	lines := []string{
		"cwd: " + cwd,
		fmt.Sprintf("os: %s (%s)", osName(), machine()),
		fmt.Sprintf("shell: %s (commands run in bash -lc)", shell),
		"date: " + time.Now().Format("2006-01-02"),
	}
	if r := GitRoot(cwd); r != "" {
		lines = append(lines, "git repository: "+r)
	}
	return strings.Join(lines, "\n")
}

func machine() string {
	switch runtime.GOARCH {
	case "amd64":
		if runtime.GOOS == "windows" {
			return "AMD64"
		}
		return "x86_64"
	case "arm64":
		if runtime.GOOS == "linux" {
			return "aarch64"
		}
		if runtime.GOOS == "windows" {
			return "ARM64"
		}
		return "arm64"
	case "386":
		return "i686"
	}
	return runtime.GOARCH
}

func osName() string {
	switch runtime.GOOS {
	case "darwin":
		out, _ := exec.Command("sw_vers", "-productVersion").Output()
		return "macOS " + strings.TrimSpace(string(out))
	case "linux":
		b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
		return "Linux " + strings.TrimSpace(string(b))
	case "windows":
		return "Windows " + windowsRelease()
	}
	return runtime.GOOS
}

// UserFile is the person's own instructions for every session: AGENTS.md in the
// home directory; "" when there is none.
func UserFile() string {
	f := home.Path("AGENTS.md")
	if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
		return f
	}
	return ""
}

// ReadText reads a text file as text: invalid UTF-8 replaced, line ends as "\n".
func ReadText(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	b = bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
	return strings.ToValidUTF8(string(b), "�"), nil
}

// FrontMatter is the `key: value` lines between the two `---` lines that open a
// SKILL.md; a value may be quoted or run over indented lines after `>` or `|`.
func FrontMatter(text string) map[string]string {
	lines := strings.Split(text, "\n")
	out := map[string]string{}
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return out
	}
	key := ""
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			break
		}
		if key != "" && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			out[key] = strings.TrimSpace(out[key] + " " + strings.TrimSpace(line))
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" || strings.HasPrefix(strings.TrimLeft(name, " \t"), "#") {
			continue
		}
		key, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch value {
		case ">", "|", ">-", "|-":
			out[key] = ""
		default:
			out[key] = strings.Trim(value, "\"'")
		}
	}
	return out
}

// SkillDirs is where skills are looked for: the person's own, then (in a folder
// they trust) the repository's and cwd's.
func SkillDirs(cwd string, project bool) []string {
	dirs := []string{home.Path("skills")}
	if project {
		for _, base := range repoAndCwd(cwd) {
			dirs = append(dirs, filepath.Join(base, ".agents", "skills"), filepath.Join(base, ".freehand", "skills"))
		}
	}
	return dirs
}

// repoAndCwd is the repository root of cwd and cwd itself, once each.
func repoAndCwd(cwd string) []string {
	c := resolve(cwd)
	root := GitRoot(c)
	if root == "" {
		root = c
	}
	if root == c {
		return []string{c}
	}
	return []string{root, c}
}

// Skill is a directory with a SKILL.md that opens with a name and a description.
type Skill struct {
	Name, Description, Path string
	// ModelInvocation: the skill is offered to the model (not marked
	// disable-model-invocation).
	ModelInvocation bool
}

// Skills is one entry per name; a later directory (the project's) replaces an
// earlier one (the person's).
func Skills(cwd string, project bool) []Skill {
	byName := map[string]int{}
	var out []Skill
	for _, root := range SkillDirs(cwd, project) {
		files, _ := filepath.Glob(filepath.Join(root, "*", "SKILL.md"))
		sort.Strings(files)
		for _, f := range files {
			text, err := ReadText(f)
			if err != nil {
				continue
			}
			meta := FrontMatter(clip(text, 8000))
			name := meta["name"]
			if name == "" {
				name = filepath.Base(filepath.Dir(f))
			}
			inv := strings.ToLower(strings.TrimSpace(meta["disable-model-invocation"]))
			s := Skill{Name: name, Description: clip(strings.Join(strings.Fields(meta["description"]), " "), 500),
				Path: f, ModelInvocation: inv != "true" && inv != "yes" && inv != "1"}
			if i, ok := byName[name]; ok {
				out[i] = s
			} else {
				byName[name] = len(out)
				out = append(out, s)
			}
		}
	}
	return out
}

// MCPServers is the names of the person's MCP servers.
func MCPServers(settings *config.Doc) []string {
	var names []string
	settings.Get("mcp_servers").ForEach(func(k, v gjson.Result) bool {
		if v.IsObject() && (truthy(v.Get("command")) || truthy(v.Get("url"))) {
			names = append(names, k.String())
		}
		return true
	})
	return names
}

// MCPNote is what the first message says about the MCP servers.
func MCPNote(names []string, command string) string {
	rows := make([]string, len(names))
	for i, n := range names {
		rows[i] = "- " + n
	}
	return "<mcp_servers>\nMCP servers the person has set up, reached from bash: " +
		fmt.Sprintf("`%s tools <server>` lists a server's tools, `%s tools <server> <tool>` shows one with its "+
			"input schema, and `%s call <server> <tool> '<JSON arguments>'` calls it.\n", command, command, command) +
		strings.Join(rows, "\n") + "\n</mcp_servers>"
}

// OwnCommand is how a command the model runs reaches this Freehand: `freehand`
// when that name on PATH is this executable, else its quoted path.
func OwnCommand() string {
	self, err := os.Executable()
	if err != nil {
		return "freehand"
	}
	if found, err := exec.LookPath("freehand"); err == nil && filepath.Dir(resolve(found)) == filepath.Dir(resolve(self)) {
		return "freehand"
	}
	return ShellQuote(filepath.ToSlash(self))
}

// ShellQuote quotes s for a POSIX shell when it needs it.
func ShellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./-_") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ContextBlock is the environment and instructions sent once, at the start of a
// session's first message: the person's AGENTS.md, the project's (when project),
// the skills and the MCP servers. mcpNames nil means the configured servers.
func ContextBlock(cwd string, maxChars int, project bool, mcpNames []string) string {
	if maxChars <= 0 {
		maxChars = 40000
	}
	parts := []string{"<environment>\n" + Environment(cwd) + "\n</environment>"}
	type file struct{ path, tag string }
	var files []file
	if mine := UserFile(); mine != "" {
		files = append(files, file{mine, "user_instructions"})
	}
	if project {
		for _, f := range FindProjectFiles(cwd) {
			files = append(files, file{f, "project_instructions"})
		}
	}
	for _, f := range files {
		text, err := ReadText(f.path)
		if err != nil {
			continue
		}
		if len([]rune(text)) > maxChars {
			text = clip(text, maxChars) + "\n…[truncated; full file: " + f.path + "]"
		}
		parts = append(parts, fmt.Sprintf("<%s path=\"%s\">\n%s\n</%s>", f.tag, f.path, strings.TrimSpace(text), f.tag))
	}
	var rows []string
	for _, s := range Skills(cwd, project) {
		if s.ModelInvocation {
			rows = append(rows, fmt.Sprintf("- %s: %s (%s)", s.Name, s.Description, s.Path))
		}
	}
	if len(rows) > 0 {
		parts = append(parts, "<skills>\nInstructions the person keeps for particular kinds of task, one file each. Read a "+
			"file when your task matches its description.\n"+strings.Join(rows, "\n")+"\n</skills>")
	}
	if mcpNames == nil {
		mcpNames = MCPServers(config.LoadSettings())
	}
	if len(mcpNames) > 0 {
		parts = append(parts, MCPNote(mcpNames, OwnCommand()+" mcp"))
	}
	return "<context>\n" + strings.Join(parts, "\n") + "\n</context>\n\n"
}

// CredentialsProblem says, in words for the person, why a session with this
// config has nothing to sign its requests with; "" when it has, and for any
// service but the public ones (a gateway or a local server may need no key).
func CredentialsProblem(cfg *config.Doc) string {
	name := orDefault(cfg.Get("provider"), config.ProviderResponses)
	if name == config.ProviderCopilot {
		return "GitHub Copilot is not supported in this build of Freehand."
	}
	prov := config.DefaultsOf(name)
	mode := orDefault(cfg.Get("auth"), "auto")
	env := orDefault(cfg.Get("api_key_env"), prov.APIKeyEnv)
	if mode == "google" {
		return auth.GoogleProblem()
	}
	if mode == "none" || name == config.ProviderChat {
		return ""
	}
	if strings.TrimRight(orDefault(cfg.Get("api_base"), prov.APIBase), "/") != strings.TrimRight(prov.APIBase, "/") {
		return ""
	}
	if name == config.ProviderResponses && (mode == "auto" || mode == "chatgpt") && auth.NewStore().HasLogin() {
		return ""
	}
	if (mode == "auto" || mode == "api_key") && auth.APIKey(env) != "" {
		return ""
	}
	if name == config.ProviderAnthropic {
		return fmt.Sprintf("No Anthropic API key. Save one with `freehand login anthropic`, or set %s.\n"+
			"(Claude subscriptions cannot be used; Claude models need an API key.)", env)
	}
	if mode == "chatgpt" {
		return "Not signed in with ChatGPT. Run `freehand login`."
	}
	return "Not signed in. One of these sets Freehand up:\n" +
		"  freehand login             sign in with ChatGPT (uses your Plus or Pro plan)\n" +
		fmt.Sprintf("  freehand login openai      save an OpenAI API key (or set %s)\n", env) +
		"  freehand login anthropic   save an Anthropic API key and use Claude models"
}
