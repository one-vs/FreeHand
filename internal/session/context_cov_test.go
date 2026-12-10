package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
)

// isolate points the home directory into a fresh temporary folder and clears
// the keys a test could otherwise pick up from the machine.
func isolate(t *testing.T) string {
	t.Helper()
	h := t.TempDir()
	t.Setenv(home.EnvHome, h)
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "COPILOT_GITHUB_TOKEN", "TEST_KEY_ENV"} {
		t.Setenv(k, "")
	}
	return h
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeSettings(t *testing.T, raw string) {
	t.Helper()
	d, err := config.ParseDoc([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteSettings(d); err != nil {
		t.Fatal(err)
	}
}

func TestGitRootIsEmptyOutsideARepositoryAndTheTopInside(t *testing.T) {
	isolate(t)
	plain := t.TempDir()
	if r := GitRoot(plain); r != "" {
		t.Fatalf("GitRoot of a plain folder = %q", r)
	}
	if r := GitRoot(filepath.Join(plain, "missing")); r != "" {
		t.Fatalf("GitRoot of a missing folder = %q", r)
	}
	repo := t.TempDir()
	gitInit(t, repo)
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := GitRoot(sub), resolve(repo); !samePath(got, want) {
		t.Fatalf("GitRoot(sub) = %q, want %q", got, want)
	}
	if got := ProjectKey(sub); !samePath(got, resolve(repo)) {
		t.Fatalf("ProjectKey(sub) = %q, want the repository", got)
	}
	if got := ProjectKey(plain); !samePath(got, resolve(plain)) {
		t.Fatalf("ProjectKey(plain) = %q, want the folder", got)
	}
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func TestTrustIsKeptPerProjectAndSharedByItsSubfolders(t *testing.T) {
	isolate(t)
	repo := t.TempDir()
	gitInit(t, repo)
	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()

	if tr, ok := Trust(sub); tr || ok {
		t.Fatalf("before any answer: trusted=%v ok=%v", tr, ok)
	}
	if err := SetTrust(sub, true); err != nil {
		t.Fatal(err)
	}
	if tr, ok := Trust(repo); !tr || !ok {
		t.Fatalf("the repository after trusting a subfolder: trusted=%v ok=%v", tr, ok)
	}
	if tr, ok := Trust(other); tr || ok {
		t.Fatalf("an unrelated folder: trusted=%v ok=%v", tr, ok)
	}
	if err := SetTrust(other, false); err != nil {
		t.Fatal(err)
	}
	if tr, ok := Trust(other); tr || !ok {
		t.Fatalf("a folder marked untrusted: trusted=%v ok=%v", tr, ok)
	}
	// the first decision is still there after the second was written
	if tr, ok := Trust(sub); !tr || !ok {
		t.Fatalf("the repository after another folder was recorded: trusted=%v ok=%v", tr, ok)
	}
	if err := SetTrust(repo, false); err != nil {
		t.Fatal(err)
	}
	if tr, ok := Trust(sub); tr || !ok {
		t.Fatalf("after changing the answer: trusted=%v ok=%v", tr, ok)
	}
}

func TestTrustIgnoresProjectsThatAreNotAnObject(t *testing.T) {
	isolate(t)
	writeSettings(t, `{"projects": ["x"]}`)
	if tr, ok := Trust(t.TempDir()); tr || ok {
		t.Fatalf("trusted=%v ok=%v", tr, ok)
	}
	dir := t.TempDir()
	if err := SetTrust(dir, true); err != nil {
		t.Fatal(err)
	}
	if tr, ok := Trust(dir); !tr || !ok {
		t.Fatalf("after SetTrust over a broken projects value: trusted=%v ok=%v", tr, ok)
	}
}

func TestProjectFilesAreFoundFromTheRepositoryRootDownOneEach(t *testing.T) {
	isolate(t)
	repo := t.TempDir()
	gitInit(t, repo)
	mid := filepath.Join(repo, "mid")
	leaf := filepath.Join(mid, "leaf")
	write(t, filepath.Join(repo, "AGENTS.md"), "root")
	write(t, filepath.Join(mid, "CLAUDE.md"), "mid")
	write(t, filepath.Join(leaf, "AGENTS.md"), "leaf agents")
	write(t, filepath.Join(leaf, "CLAUDE.md"), "leaf claude")

	got := FindProjectFiles(leaf)
	want := []string{"AGENTS.md", filepath.Join("mid", "CLAUDE.md"), filepath.Join("mid", "leaf", "AGENTS.md")}
	if len(got) != len(want) {
		t.Fatalf("FindProjectFiles = %v", got)
	}
	for i, w := range want {
		if !strings.HasSuffix(got[i], string(filepath.Separator)+w) {
			t.Fatalf("file %d = %q, want …%s (all: %v)", i, got[i], w, got)
		}
	}
}

func TestProjectFilesOutsideARepositoryAreOnlyTheFoldersOwn(t *testing.T) {
	isolate(t)
	parent := t.TempDir()
	write(t, filepath.Join(parent, "AGENTS.md"), "parent")
	cwd := filepath.Join(parent, "work")
	if err := os.MkdirAll(filepath.Join(cwd, "AGENTS.md"), 0o755); err != nil { // a directory, not a file
		t.Fatal(err)
	}
	if got := FindProjectFiles(cwd); len(got) != 0 {
		t.Fatalf("FindProjectFiles = %v, want none", got)
	}
	write(t, filepath.Join(cwd, "CLAUDE.md"), "own")
	if got := FindProjectFiles(cwd); len(got) != 1 || filepath.Base(got[0]) != "CLAUDE.md" {
		t.Fatalf("FindProjectFiles = %v, want the folder's CLAUDE.md", got)
	}
}

func TestWithinTellsAPathInsideFromOneBesideIt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	for _, c := range []struct {
		p    string
		want bool
	}{
		{root, true},
		{filepath.Join(root, "a", "b"), true},
		{filepath.Join(root, "..dots"), true},
		{root + "x", false},
		{filepath.Dir(root), false},
		{filepath.Join(filepath.Dir(root), "other"), false},
	} {
		if got := within(c.p, root); got != c.want {
			t.Errorf("within(%q) = %v, want %v", c.p, got, c.want)
		}
	}
}

func TestEnvironmentNamesTheFolderSystemShellAndRepository(t *testing.T) {
	isolate(t)
	t.Setenv("SHELL", "/usr/local/bin/zsh")
	plain := t.TempDir()
	env := Environment(plain)
	for _, want := range []string{"cwd: " + plain, "shell: zsh (commands run in bash -lc)", "date: "} {
		if !strings.Contains(env, want) {
			t.Fatalf("Environment lacks %q:\n%s", want, env)
		}
	}
	if !strings.Contains(env, "os: "+osName()+" ("+machine()+")") {
		t.Fatalf("Environment lacks the system line:\n%s", env)
	}
	if strings.Contains(env, "git repository:") {
		t.Fatalf("a plain folder is named a repository:\n%s", env)
	}
	if runtime.GOOS == "windows" && !strings.HasPrefix(osName(), "Windows ") {
		t.Fatalf("osName on Windows = %q", osName())
	}
	if machine() == "" {
		t.Fatal("machine is empty")
	}

	t.Setenv("SHELL", "")
	repo := t.TempDir()
	gitInit(t, repo)
	env = Environment(repo)
	if !strings.Contains(env, "shell: sh ") || !strings.Contains(env, "git repository: ") {
		t.Fatalf("Environment in a repository without SHELL:\n%s", env)
	}
}

func TestReadTextNormalisesLineEndsAndBadBytes(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(p, []byte("a\r\nb\rc\n\xff\xfed"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadText(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != "a\nb\nc\n\uFFFDd" {
		t.Fatalf("ReadText = %q", got)
	}
	if _, err := ReadText(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Fatalf("missing file: %v", err)
	}
}

func TestUserFileIsTheHomeAgentsFileWhenItIsAFile(t *testing.T) {
	h := isolate(t)
	if f := UserFile(); f != "" {
		t.Fatalf("no file: %q", f)
	}
	if err := os.MkdirAll(filepath.Join(h, "AGENTS.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if f := UserFile(); f != "" {
		t.Fatalf("a directory: %q", f)
	}
	if err := os.Remove(filepath.Join(h, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h, "AGENTS.md"), "mine")
	if f := UserFile(); f != filepath.Join(h, "AGENTS.md") {
		t.Fatalf("a file: %q", f)
	}
}

func TestFrontMatter(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       map[string]string
	}{
		{"empty", "", map[string]string{}},
		{"no opening line", "name: x\n---\n", map[string]string{}},
		{"plain and quoted", "---\nname: one\ndescription: \"two words\"\nother: 'single'\n---\nbody: no",
			map[string]string{"name": "one", "description": "two words", "other": "single"}},
		{"folded value", "---\ndescription: >\n  first line\n  second line\nname: n\n---",
			map[string]string{"description": "first line second line", "name": "n"}},
		{"literal with tab", "---\ndescription: |-\n\tkept\n---", map[string]string{"description": "kept"}},
		{"comments and junk", "---\n# note: skipped\nno colon here\n: empty name\nkey: v:with:colons\n---",
			map[string]string{"key": "v:with:colons"}},
		{"no closing line", "---\nname: open", map[string]string{"name": "open"}},
		{"indented line before any key", "---\n  stray\nname: n\n---", map[string]string{"name": "n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := FrontMatter(c.text)
			if len(got) != len(c.want) {
				t.Fatalf("FrontMatter = %v, want %v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Fatalf("[%s] = %q, want %q (all %v)", k, got[k], v, got)
				}
			}
		})
	}
}

func skill(t *testing.T, root, dir, front string) {
	t.Helper()
	write(t, filepath.Join(root, dir, "SKILL.md"), front)
}

func TestSkillsFromHomeAndProjectOnePerName(t *testing.T) {
	h := isolate(t)
	cwd := t.TempDir()
	mine := filepath.Join(h, "skills")
	skill(t, mine, "alpha", "---\nname: alpha\ndescription: mine\n  over two lines\n---\n")
	skill(t, mine, "unnamed", "---\ndescription: has no name\n---\n")
	skill(t, mine, "hidden", "---\nname: hidden\ndescription: x\ndisable-model-invocation: Yes\n---\n")
	skill(t, mine, "long", "---\nname: long\ndescription: "+strings.Repeat("é", 600)+"\n---\n")
	write(t, filepath.Join(mine, "notaskill", "README.md"), "x")
	skill(t, filepath.Join(cwd, ".agents", "skills"), "alpha", "---\nname: alpha\ndescription: the project's\n---\n")
	skill(t, filepath.Join(cwd, ".freehand", "skills"), "beta", "---\nname: beta\ndescription: b\n---\n")

	byName := func(list []Skill) map[string]Skill {
		m := map[string]Skill{}
		for _, s := range list {
			if _, dup := m[s.Name]; dup {
				t.Fatalf("name %q twice in %v", s.Name, list)
			}
			m[s.Name] = s
		}
		return m
	}

	own := byName(Skills(cwd, false))
	if len(own) != 4 {
		t.Fatalf("without the project: %v", own)
	}
	if own["alpha"].Description != "mine over two lines" {
		t.Fatalf("alpha = %+v", own["alpha"])
	}
	if s, ok := own["unnamed"]; !ok || s.Description != "has no name" || !s.ModelInvocation {
		t.Fatalf("a skill without a name takes its folder's: %+v", own)
	}
	if own["hidden"].ModelInvocation {
		t.Fatal("disable-model-invocation: Yes still offered to the model")
	}
	if n := len([]rune(own["long"].Description)); n != 500 {
		t.Fatalf("long description is %d characters", n)
	}

	all := byName(Skills(cwd, true))
	if len(all) != 5 {
		t.Fatalf("with the project: %v", all)
	}
	if all["alpha"].Description != "the project's" || !strings.Contains(all["alpha"].Path, ".agents") {
		t.Fatalf("the project's skill does not replace the person's: %+v", all["alpha"])
	}
	if _, ok := all["beta"]; !ok {
		t.Fatal(".freehand/skills is not read")
	}
	dirs := SkillDirs(cwd, true)
	if dirs[0] != mine || len(dirs) != 3 {
		t.Fatalf("SkillDirs = %v", dirs)
	}
	if d := SkillDirs(cwd, false); len(d) != 1 {
		t.Fatalf("SkillDirs without the project = %v", d)
	}
}

func TestSkillDirsOfASubfolderIncludeTheRepositoryRoot(t *testing.T) {
	isolate(t)
	repo := t.TempDir()
	gitInit(t, repo)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := repoAndCwd(sub); len(got) != 2 || !samePath(got[0], resolve(repo)) || !samePath(got[1], resolve(sub)) {
		t.Fatalf("repoAndCwd(sub) = %v", got)
	}
	if got := repoAndCwd(repo); len(got) != 1 {
		t.Fatalf("repoAndCwd(root) = %v", got)
	}
	if got := SkillDirs(sub, true); len(got) != 5 {
		t.Fatalf("SkillDirs(sub) = %v", got)
	}
}

func TestMCPServersAreTheOnesWithACommandOrAddress(t *testing.T) {
	d, err := config.ParseDoc([]byte(`{"mcp_servers": {
		"local": {"command": "run-me"},
		"remote": {"url": "https://example.invalid/mcp"},
		"blank": {"command": ""},
		"off": {"command": null},
		"text": "not an object"}}`))
	if err != nil {
		t.Fatal(err)
	}
	got := MCPServers(d)
	if strings.Join(got, ",") != "local,remote" {
		t.Fatalf("MCPServers = %v", got)
	}
	if got := MCPServers(config.NewDoc()); len(got) != 0 {
		t.Fatalf("no servers: %v", got)
	}
	note := MCPNote([]string{"a", "b"}, "fh mcp")
	for _, want := range []string{"<mcp_servers>\n", "`fh mcp tools <server>`", "`fh mcp call <server> <tool> '<JSON arguments>'`", "\n- a\n- b\n</mcp_servers>"} {
		if !strings.Contains(note, want) {
			t.Fatalf("MCPNote lacks %q:\n%s", want, note)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "''",
		"plain/path-1.0_x": "plain/path-1.0_x",
		"C:/Program Files": "'C:/Program Files'",
		"it's":             `'it'"'"'s'`,
		"$HOME":            "'$HOME'",
		"a\nb":             "'a\nb'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOwnCommandIsAQuotedPathWhenFreehandOnPathIsAnotherProgram(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	got := OwnCommand()
	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	if got != ShellQuote(filepath.ToSlash(self)) {
		t.Fatalf("OwnCommand = %q, want the quoted test binary", got)
	}
	if strings.Contains(got, `\`) {
		t.Fatalf("OwnCommand keeps backslashes: %q", got)
	}
}

func TestContextBlockCarriesInstructionsSkillsAndServers(t *testing.T) {
	h := isolate(t)
	cwd := t.TempDir()
	write(t, filepath.Join(h, "AGENTS.md"), "  person's rules  \r\n")
	write(t, filepath.Join(cwd, "AGENTS.md"), strings.Repeat("p", 50))
	skill(t, filepath.Join(h, "skills"), "s1", "---\nname: s1\ndescription: offered\n---\n")
	skill(t, filepath.Join(h, "skills"), "s2", "---\nname: s2\ndescription: kept back\ndisable-model-invocation: true\n---\n")
	writeSettings(t, `{"mcp_servers": {"files": {"command": "x"}}}`)

	block := ContextBlock(cwd, 20, true, nil)
	if !strings.HasPrefix(block, "<context>\n<environment>\ncwd: "+cwd) || !strings.HasSuffix(block, "\n</context>\n\n") {
		t.Fatalf("frame:\n%s", block)
	}
	for _, want := range []string{
		"<user_instructions path=\"" + filepath.Join(h, "AGENTS.md") + "\">\nperson's rules\n</user_instructions>",
		"<project_instructions path=\"" + filepath.Join(cwd, "AGENTS.md") + "\">\n" + strings.Repeat("p", 20) +
			"\n…[truncated; full file: " + filepath.Join(cwd, "AGENTS.md") + "]\n</project_instructions>",
		"- s1: offered (",
		"<mcp_servers>", "- files",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "- s2:") {
		t.Fatalf("a skill kept from the model is listed:\n%s", block)
	}
	if got := UserText(block + "my question"); got != "my question" {
		t.Fatalf("UserText of the first message = %q", got)
	}

	plain := ContextBlock(cwd, 0, false, []string{})
	if strings.Contains(plain, "project_instructions") || strings.Contains(plain, "<mcp_servers>") {
		t.Fatalf("without the project and with no servers:\n%s", plain)
	}
	if !strings.Contains(plain, "person's rules") {
		t.Fatalf("the person's own file is left out of a non-project session:\n%s", plain)
	}
}

func TestContextBlockWithNothingConfiguredIsOnlyTheEnvironment(t *testing.T) {
	isolate(t)
	cwd := t.TempDir()
	block := ContextBlock(cwd, -1, true, nil)
	if strings.Contains(block, "_instructions") || strings.Contains(block, "<skills>") || strings.Contains(block, "<mcp_servers>") {
		t.Fatalf("block:\n%s", block)
	}
	if strings.Count(block, "<environment>") != 1 {
		t.Fatalf("block:\n%s", block)
	}
}

func TestCredentialsProblem(t *testing.T) {
	isolate(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "missing.json"))
	cfg := func(raw string) *config.Doc {
		d, err := config.ParseDoc([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, c := range []struct {
		name, cfg, env, want string
	}{
		{"copilot", `{"provider":"copilot"}`, "", "not supported"},
		{"anthropic without a key", `{"provider":"anthropic"}`, "", "No Anthropic API key"},
		{"anthropic names its variable", `{"provider":"anthropic","api_key_env":"TEST_KEY_ENV"}`, "", "set TEST_KEY_ENV"},
		{"anthropic with a key", `{"provider":"anthropic","api_key_env":"TEST_KEY_ENV"}`, "k", ""},
		{"chat needs nothing", `{"provider":"openai-chat"}`, "", ""},
		{"auth none", `{"provider":"anthropic","auth":"none"}`, "", ""},
		{"another address", `{"provider":"openai-responses","api_base":"http://127.0.0.1:1/v1"}`, "", ""},
		{"same address with a slash", `{"provider":"openai-responses","api_base":"https://api.openai.com/v1/"}`, "", "Not signed in."},
		{"chatgpt mode", `{"auth":"chatgpt"}`, "", "Not signed in with ChatGPT"},
		{"default without a key", `{}`, "", "freehand login openai"},
		{"default with a key", `{"api_key_env":"TEST_KEY_ENV"}`, "k", ""},
		{"api key mode with a key", `{"auth":"api_key","api_key_env":"TEST_KEY_ENV"}`, "k", ""},
		{"google without credentials", `{"auth":"google"}`, "", "does not exist"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("TEST_KEY_ENV", c.env)
			got := CredentialsProblem(cfg(c.cfg))
			if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("CredentialsProblem = %q, want %q", got, c.want)
			}
		})
	}
}
